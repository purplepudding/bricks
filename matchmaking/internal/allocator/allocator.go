package allocator

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	allocatorv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/allocator"
	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/lib/clients/grpccli"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
)

// allocatorScope is the OTel instrumentation scope shared by the allocator
// worker's tracing and metrics. When no provider is installed (export
// disabled), every instrument below is a no-op and the recording paths cost
// nothing.
const allocatorScope = "matchmaking-allocator"

// RPC tag value for the external.call_errors counter: the allocation call.
const rpcAllocate = "allocate"

// Histogram bucket boundaries for allocation call round-trips, mirroring the
// matchmaking worker's latency sizing: calls cluster at single-digit
// milliseconds under load, and a persistently slow service pushes the tail
// into the seconds.
var allocationBoundaries = []float64{0.5, 1, 2.5, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000}

// ServerAllocator is the seam through which the allocator worker delegates
// server allocation. The external implementation speaks the standalone
// allocation contract: a completed match goes in, the match with its
// allocated server endpoint comes back.
//
// The contract obliges implementations to allocate at most one server per
// match identity — queue delivery is at least once, so a repeated request
// for the same match must return the already-allocated server. The seam
// keeps one in-flight allocation per match on the Bricks side, so it never
// issues duplicate calls itself.
type ServerAllocator interface {
	// AllocateServer assigns a game server to the match and returns its
	// endpoint. A nil server with a nil error is not a valid outcome: a
	// successful allocation always carries an endpoint.
	AllocateServer(ctx context.Context, match core.Match) (core.Server, error)
}

// allocatorMetrics holds the OTel instruments the allocator records around
// the allocation flow: external-call failures by RPC, allocation call
// round-trip latency, matches lost to retry exhaustion, and the current
// backlog of allocations in flight — the signal for a persistently slow
// external service.
type allocatorMetrics struct {
	callErrors metric.Int64Counter       // bricks.matchmaking.external.call_errors (rpc)
	duration   metric.Float64Histogram   // bricks.matchmaking.allocation.duration (ms)
	dissolved  metric.Int64Counter       // bricks.matchmaking.matches.dissolved
	inFlight   metric.Int64UpDownCounter // bricks.matchmaking.allocation.in_flight
}

// newAllocatorMetrics registers the allocator's instruments on the global
// meter. With no provider installed the instruments are no-ops.
func newAllocatorMetrics() allocatorMetrics {
	m := otel.Meter(allocatorScope)
	return allocatorMetrics{
		callErrors: counter(m, "bricks.matchmaking.external.call_errors",
			"External allocator call failures, counted by RPC."),
		duration: float64Histogram(m, "bricks.matchmaking.allocation.duration",
			"Allocation call round-trip latency, in milliseconds.", "ms", allocationBoundaries),
		dissolved: counter(m, "bricks.matchmaking.matches.dissolved",
			"Matches dissolved after their allocation retry cap was exhausted."),
		inFlight: upDownCounter(m, "bricks.matchmaking.allocation.in_flight",
			"Allocations currently in flight: the backlog of matches awaiting a server."),
	}
}

// externalAllocator resolves allocations by calling the external service
// over the standalone allocation contract: one unary AllocateServer call per
// match, traced as its own span carrying the contract payload out as
// attributes (match id, seated-player count) and the allocated server name
// back. The call runs on the caller's context so cancellation and deadlines
// propagate, and the W3C trace context travels on the wire (grpccli
// instrumentation), so the external service can correlate its allocation
// spans with Bricks' trace of the match.
type externalAllocator struct {
	client  allocatorv1.ServerAllocatorServiceClient
	tracer  trace.Tracer
	metrics allocatorMetrics
}

// AllocateServer allocates a server for the match. The response echoes the
// allocation key (the contract's defense against answering the wrong
// allocation): a mismatch is treated as a call failure. Failures are counted
// on the call_errors counter by RPC and recorded on the span; a successful
// call's round-trip is timed.
func (a *externalAllocator) AllocateServer(ctx context.Context, match core.Match) (core.Server, error) {
	players := playerInfoList(match.Players())

	ctx, span := a.tracer.Start(ctx, "matchmaking.external.allocate",
		trace.WithAttributes(
			attribute.String("matchmaking.match.id", match.MatchId),
			attribute.Int("matchmaking.match.player_count", len(players)),
		))
	defer span.End()

	start := time.Now()
	resp, err := a.client.AllocateServer(ctx, &allocatorv1.AllocateServerRequest{
		MatchId: match.MatchId,
		Players: players,
	})
	if err != nil {
		a.metrics.callErrors.Add(ctx, 1, metric.WithAttributes(attribute.String("rpc", rpcAllocate)))
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return core.Server{}, fmt.Errorf("external allocation call failed: %w", err)
	}

	// The response must answer the allocation that was issued: the echoed
	// match id is the idempotency key made explicit on both sides of the
	// wire.
	if resp.GetMatchId() != match.MatchId {
		err := fmt.Errorf("allocator echoed match id %q, want %q", resp.GetMatchId(), match.MatchId)
		a.metrics.callErrors.Add(ctx, 1, metric.WithAttributes(attribute.String("rpc", rpcAllocate)))
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return core.Server{}, err
	}

	// Successful allocation: the round-trip is timed. The allocated server's
	// name comes back on the span; the endpoint address is not traced (it is
	// a contact string, mirroring the decider's treatment of player
	// addresses).
	a.metrics.duration.Record(ctx, float64(time.Since(start).Microseconds())/1000)
	span.SetAttributes(attribute.String("matchmaking.server.name", resp.GetServer().GetName()))

	return core.Server{
		Name:    resp.GetServer().GetName(),
		Address: resp.GetServer().GetAddress(),
	}, nil
}

// playerInfo converts a core.Player into the external contract's read-only
// PlayerInfo payload. Player state is Bricks-internal and is not sent; the
// opaque enrollment blob is (PlayerInfo.external_data): it rides seated
// players here untouched so allocators can use whatever the player's client
// supplied at enrollment (design D9).
func playerInfo(p core.Player) *externalv1.PlayerInfo {
	return &externalv1.PlayerInfo{
		Id:             p.ID,
		Address:        p.Address,
		LatencyMs:      int32(p.Latency),
		Region:         p.Region,
		QueuedAtUnixMs: p.CreatedAt.UnixMilli(),
		ExternalData:   p.ExternalData,
	}
}

// playerInfoList converts a list of players into the external contract's
// read-only PlayerInfo payloads.
func playerInfoList(players []core.Player) []*externalv1.PlayerInfo {
	list := make([]*externalv1.PlayerInfo, 0, len(players))
	for _, p := range players {
		list = append(list, playerInfo(p))
	}
	return list
}

// NewAllocator builds the external allocator client from configuration. The
// address is required — unlike the decider seam there is no local strategy:
// allocation is enabled only by configuring an allocator, and the allocator
// worker exits without starting when none is configured. A non-empty address
// dials the external service over internal gRPC via grpccli (instrumented:
// OTel tracing, W3C trace-context propagation, and gRPC stats metrics) and
// returns an error if the dial fails — the worker fails loudly at startup
// rather than silently degrading. The connection lives for the client's
// lifetime; the process's.
func NewAllocator(allocatorAddr string) (ServerAllocator, error) {
	if allocatorAddr == "" {
		return nil, fmt.Errorf("no allocator address configured")
	}
	cc, err := grpccli.New(allocatorAddr)
	if err != nil {
		return nil, fmt.Errorf("dial external allocator service %q: %w", allocatorAddr, err)
	}
	return newExternalAllocator(cc), nil
}

// NewAllocatorFromConn builds the allocator client on an existing connection
// instead of dialing one, so callers own the connection's lifecycle. It runs
// the same production client code over any transport — tests and the
// benchmark rig inject a bufconn connection and exercise the shipped path.
func NewAllocatorFromConn(cc *grpc.ClientConn) ServerAllocator {
	return newExternalAllocator(cc)
}

func newExternalAllocator(cc *grpc.ClientConn) *externalAllocator {
	return &externalAllocator{
		client:  allocatorv1.NewServerAllocatorServiceClient(cc),
		tracer:  otel.Tracer(allocatorScope),
		metrics: newAllocatorMetrics(),
	}
}

// Instrument creation against the global meter can only fail on an invalid
// instrument name — a programming bug, not a runtime condition — so a
// failure is logged and the instrument degrades to a no-op rather than
// crashing the worker.
func counter(m metric.Meter, name, description string) metric.Int64Counter {
	c, err := m.Int64Counter(name, metric.WithDescription(description))
	if err != nil {
		slog.Error("registering counter failed; degrading to no-op", "name", name, "err", err)
		c, _ = metricnoop.NewMeterProvider().Meter(allocatorScope).Int64Counter(name)
		return c
	}
	return c
}

func float64Histogram(m metric.Meter, name, description, unit string, bounds []float64) metric.Float64Histogram {
	h, err := m.Float64Histogram(name,
		metric.WithDescription(description),
		metric.WithUnit(unit),
		metric.WithExplicitBucketBoundaries(bounds...))
	if err != nil {
		slog.Error("registering histogram failed; degrading to no-op", "name", name, "err", err)
		h, _ = metricnoop.NewMeterProvider().Meter(allocatorScope).Float64Histogram(name)
		return h
	}
	return h
}

func upDownCounter(m metric.Meter, name, description string) metric.Int64UpDownCounter {
	c, err := m.Int64UpDownCounter(name, metric.WithDescription(description))
	if err != nil {
		slog.Error("registering up-down counter failed; degrading to no-op", "name", name, "err", err)
		c, _ = metricnoop.NewMeterProvider().Meter(allocatorScope).Int64UpDownCounter(name)
		return c
	}
	return c
}
