package worker

import (
	"context"
	"fmt"
	"sync"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/lib/clients/grpccli"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
)

// MatchDecider is the seam through which the worker delegates match
// resolution. A decider receives the dequeued player and the current open
// match pool and returns a proposed match update; the worker validates the
// proposal against match configuration (the guardrail) before accepting it.
//
// The external implementation of the seam speaks the synced-pool contract:
// player submissions are unary calls, and the pool reaches the external
// service over a synchronization stream. Implementations MUST return the
// proposal the instant the decision is made — the immediacy obligation
// documented in the external contract.
type MatchDecider interface {
	// Decide resolves a match for the player against the open match pool and
	// returns the proposed update. A nil proposal with a nil error means no
	// decision was made; the player is re-enqueued.
	Decide(ctx context.Context, player core.Player, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error)
}

// LocalStubDecider is the local match-resolution strategy used when no
// external service is configured. It preserves the worker's original
// behavior: every player is seated into a new match immediately (the empty
// match id asks the worker to create a new match). On a queue that
// configures teams (design D8), each solo match carries a team label: the
// stub seats players round-robin across the queue's configured teams, so
// the proposal satisfies the worker's team guardrail and the match result
// names the team the player was seated on. A queue without teams seats
// players unlabelled, exactly as before.
type LocalStubDecider struct {
	teams []registry.Team

	mu   sync.Mutex
	next int // round-robin cursor across the configured teams
}

// NewLocalStubDecider builds the local strategy for a queue's team
// configuration. The team list is copied: the caller may mutate its slice
// afterwards.
func NewLocalStubDecider(teams []registry.Team) *LocalStubDecider {
	return &LocalStubDecider{teams: append([]registry.Team(nil), teams...)}
}

// Decide seats the player into a new match. With a team configuration the
// seat carries the next team's label in round-robin order; without one, the
// placement is unlabelled.
func (d *LocalStubDecider) Decide(_ context.Context, player core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	placement := &externalv1.PlayerPlacement{PlayerId: player.ID}
	if len(d.teams) > 0 {
		d.mu.Lock()
		label := d.teams[d.next%len(d.teams)].Label
		d.next++
		d.mu.Unlock()
		placement.TeamLabel = label
	}
	return &externalv1.ProposedMatchUpdate{
		Placements: []*externalv1.PlayerPlacement{placement},
	}, nil
}

// playerInfo converts a core.Player into the external contract's read-only
// PlayerInfo payload. Player state is Bricks-internal and is not sent; the
// opaque enrollment blob is (PlayerInfo.external_data): read-only passthrough
// for the external service's own use (design D9).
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

// Reconnect backoff for the pool sync stream: each healing attempt waits out
// the backoff before retrying, doubling it up to maxReconnectBackoff; a
// healed stream resets it. Every push carries the full pool and versions
// are monotonic, so backoff timing cannot corrupt the service's view — the
// resync push heals any gap a stream break left.
const (
	initialReconnectBackoff = 100 * time.Millisecond
	maxReconnectBackoff     = 2 * time.Second
)

// externalDecider resolves matches by calling an external service over the
// synced-pool contract: one unary SubmitPlayer per decision, with pool
// snapshots pushed on the SyncPool stream whenever the worker's view is
// newer than the last one the service received. The service decides against
// the pool it last saw; its view may be stale and the worker's guardrail
// validates whatever comes back.
//
// When the sync stream breaks (a failed push surfaces it), the decider
// marks it broken and heals it in the background: a reconnect goroutine
// retries with backoff and re-pushes the newest pool snapshot exactly once
// (the resync). Submissions continue against whatever view the service
// still holds throughout — a broken stream never blocks a decision.
type externalDecider struct {
	client externalv1.ExternalMatchmakingSyncedPoolServiceClient

	// queueID is the matchmaking queue this decider serves: the supervisor
	// builds one external decider per registry queue, and the queue's
	// identifier attributes the decider's external-call failure metrics to
	// it (metrics are attributable to the queue each decision belongs to).
	queueID string

	// ctx is the decider's lifetime context: the pool sync stream and any
	// reconnect attempt run under it. Cancelling ctx shuts the decider
	// down.
	ctx context.Context

	// tracer instruments the decider's RPCs: one child span per external
	// submission and one span per pool sync stream generation. With no
	// OTel provider installed it is a no-op.
	tracer trace.Tracer

	// metrics records external-call failures by RPC (submit/sync).
	metrics deciderMetrics

	// mu guards the sync-stream state below.
	mu           sync.Mutex
	stream       grpc.ClientStreamingClient[externalv1.SyncPoolRequest, externalv1.SyncPoolResponse]
	pushed       uint64                // highest pool version pushed on the stream
	latest       *externalv1.MatchPool // newest pool snapshot a decision has seen
	reconnecting bool                  // a reconnect goroutine is healing the stream

	// streamSpan is the current stream generation's trace span; it ends
	// when the stream breaks (a new generation opens on heal) or when the
	// decider shuts down. streamCtx is the context the span was started
	// with: push spans are children of the stream generation's trace.
	streamCtx  context.Context
	streamSpan trace.Span
}

// poolVersionReporter is implemented by deciders that track the newest pool
// version they pushed to the external service. The worker records pool
// version lag — its current version minus the decider's — at decision time
// through it; deciders that do not implement it (the local strategy) record
// zero lag.
type poolVersionReporter interface {
	// LastPushedPoolVersion returns the highest pool version the decider
	// has pushed to the external service.
	LastPushedPoolVersion() uint64
}

// LastPushedPoolVersion implements poolVersionReporter.
func (d *externalDecider) LastPushedPoolVersion() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pushed
}

// recordCallError counts one failed external call, attributed to the RPC
// that failed and to the queue the decider serves: external-service call
// failures are a queue-attributable matchmaking metric, so the emission
// carries the queue's identifier.
func (d *externalDecider) recordCallError(ctx context.Context, rpc string) {
	d.metrics.callErrors.Add(ctx, 1, metric.WithAttributes(
		attribute.String("rpc", rpc),
		attribute.String("queue", d.queueID),
	))
}

// Decide records the player's pool snapshot — pushing it on the sync stream
// when it is newer than the last push — then submits the player and returns
// the proposal. The submission runs on the caller's context so cancellation
// and deadlines propagate; the pool is pushed before the submission is
// issued, per the contract's immediacy obligation. The submission is traced
// as its own span: the contract payload goes out as attributes (id, region,
// latency, queued-at — deliberately not the player's Address, a contact
// string) and the proposal's match id and placement count come back.
func (d *externalDecider) Decide(ctx context.Context, player core.Player, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	d.syncPool(ctx, pool)

	ctx, span := d.tracer.Start(ctx, "matchmaking.external.submit",
		trace.WithAttributes(
			attribute.String("matchmaking.player.id", player.ID),
			attribute.String("matchmaking.player.region", player.Region),
			attribute.Int64("matchmaking.player.latency_ms", int64(player.Latency)),
			attribute.Int64("matchmaking.player.queued_at_unix_ms", player.CreatedAt.UnixMilli()),
		))
	defer span.End()

	resp, err := d.client.SubmitPlayer(ctx, &externalv1.SubmitPlayerRequest{
		Player: playerInfo(player),
	})
	if err != nil {
		d.recordCallError(ctx, rpcSubmit)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("external matchmaking call failed: %w", err)
	}
	span.SetAttributes(
		attribute.String("matchmaking.match.id", resp.GetUpdate().GetMatchId()),
		attribute.Int("matchmaking.match.placement_count", len(resp.GetUpdate().GetPlacements())),
	)
	return resp.GetUpdate(), nil
}

// syncPool records pool as the newest snapshot a decision has seen and
// pushes it on the sync stream when it is newer than the last push. A
// successful push is recorded as a span on the stream's trace, tagged with
// the version the service just received. A failed send marks the stream
// broken — recorded on the stream's span — counts the failure, and starts a
// background reconnect; snapshots recorded while the stream is down are
// re-pushed by the resync once the stream heals.
func (d *externalDecider) syncPool(ctx context.Context, pool *externalv1.MatchPool) {
	d.mu.Lock()
	if d.stream != nil && pool.GetVersion() > d.pushed {
		if err := d.stream.Send(&externalv1.SyncPoolRequest{Pool: pool}); err != nil {
			// The stream is broken: record the break on the stream's span
			// and end the generation, count the failed sync, and start
			// healing in the background.
			d.recordCallError(ctx, rpcSync)
			if d.streamSpan != nil {
				d.streamSpan.RecordError(err)
				d.streamSpan.SetStatus(codes.Error, err.Error())
				d.streamSpan.End()
				d.streamSpan = nil
			}
			d.stream = nil
			if !d.reconnecting {
				d.reconnecting = true
				go d.reconnect()
			}
		} else {
			d.pushed = pool.GetVersion()
			// One span per push, tagged with the version now in the
			// service's view.
			_, push := d.tracer.Start(d.streamCtx, "matchmaking.pool.push",
				trace.WithAttributes(attribute.Int64("matchmaking.sync.pool_version", int64(pool.GetVersion()))))
			push.End()
		}
	}
	if pool != nil && (d.latest == nil || pool.GetVersion() >= d.latest.GetVersion()) {
		d.latest = pool
	}
	d.mu.Unlock()
}

// reconnect heals a broken pool sync stream until the stream is back or the
// decider's context is cancelled. It waits out the reconnect backoff, then
// retries opening the stream; on success it publishes the fresh stream (and
// its trace generation, recorded with the reconnect event) and re-pushes the
// newest pool snapshot exactly once (the resync), in one critical section so
// decisions see a consistent (stream, pushed) pair. Versions are monotonic
// and every push carries the full pool, so the resync is idempotent and
// self-healing: the service's view catches up without any per-push ack
// tracking client-side. A failed resync ends the candidate generation, keeps
// the stream broken, and the loop keeps healing.
func (d *externalDecider) reconnect() {
	backoff := initialReconnectBackoff
	for {
		timer := time.NewTimer(backoff)
		select {
		case <-d.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		timer.Stop()

		// A healing attempt opens a fresh stream generation, traced from its
		// start so the stream RPC carries the generation's W3C context.
		genCtx, gen := d.tracer.Start(d.ctx, "matchmaking.pool.sync")
		stream, err := d.client.SyncPool(genCtx)
		if err != nil {
			// The stream could not be opened: record the failed attempt on
			// the generation's trace, count the failed sync, and keep
			// healing with a longer backoff.
			gen.RecordError(err)
			gen.SetStatus(codes.Error, err.Error())
			gen.End()
			d.recordCallError(d.ctx, rpcSync)
			if backoff < maxReconnectBackoff {
				backoff *= 2
			}
			continue
		}

		// The healed stream's generation is live.
		gen.AddEvent("pool sync stream reconnected")

		d.mu.Lock()
		if d.latest != nil {
			if err := stream.Send(&externalv1.SyncPoolRequest{Pool: d.latest}); err != nil {
				d.mu.Unlock()
				gen.RecordError(err)
				gen.SetStatus(codes.Error, err.Error())
				gen.End()
				if backoff < maxReconnectBackoff {
					backoff *= 2
				}
				continue
			}
			d.pushed = d.latest.GetVersion()
			// The resync: the newest snapshot, exactly once.
			gen.AddEvent("pool resynced", trace.WithAttributes(
				attribute.Int64("matchmaking.sync.pool_version", int64(d.latest.GetVersion())),
			))
		}
		d.stream = stream
		d.streamCtx = genCtx
		d.streamSpan = gen
		d.reconnecting = false
		d.mu.Unlock()
		return
	}
}

// NewDecider builds the worker's match decider from configuration. An empty
// external address disables the seam: the local strategy runs and the
// external service is never called; the local strategy is built on the
// queue's team configuration so its solo matches carry the queue's team
// labels. A non-empty address dials the external service over internal gRPC
// via grpccli (instrumented: OTel tracing, W3C trace-context propagation,
// and gRPC stats metrics), opens the pool synchronization stream, and
// returns an error if either fails — the worker fails loudly at startup
// rather than silently degrading. The connection lives for the decider's
// lifetime; the stream's lifetime is the process's. The queueID attributes
// the decider's external-call failure metrics to the queue it serves: the
// supervisor builds one decider per registry queue.
func NewDecider(externalAddr string, teams []registry.Team, queueID string) (MatchDecider, error) {
	if externalAddr == "" {
		return NewLocalStubDecider(teams), nil
	}
	cc, err := grpccli.New(externalAddr)
	if err != nil {
		return nil, fmt.Errorf("dial external matchmaking service %q: %w", externalAddr, err)
	}
	decider, err := newExternalDecider(context.Background(), cc, queueID)
	if err != nil {
		_ = cc.Close()
		return nil, err
	}
	return decider, nil
}

// NewDeciderFromConn builds the external decider on an existing connection
// instead of dialing one, so callers own the connection's lifecycle. It runs
// the same production client code over any transport — tests and the
// benchmark rig inject a bufconn connection and exercise the shipped path.
// The pool synchronization stream is opened on ctx; a failure to open it is
// returned as an error. Cancelling ctx shuts the decider down.
func NewDeciderFromConn(ctx context.Context, cc *grpc.ClientConn, queueID string) (MatchDecider, error) {
	return newExternalDecider(ctx, cc, queueID)
}

// newExternalDecider builds the synced-pool decider on cc and opens the
// pool synchronization stream, failing if the stream cannot open. The stream
// gets a trace generation that ends when the stream breaks or the decider
// shuts down.
func newExternalDecider(ctx context.Context, cc *grpc.ClientConn, queueID string) (*externalDecider, error) {
	client := externalv1.NewExternalMatchmakingSyncedPoolServiceClient(cc)

	// The stream's trace generation opens before the stream itself: the RPC
	// carries the generation's W3C context, so the external service can
	// correlate the sync stream with its trace.
	spanCtx, span := otel.Tracer(observabilityScope).Start(ctx, "matchmaking.pool.sync")
	stream, err := client.SyncPool(spanCtx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.End()
		return nil, fmt.Errorf("open pool sync stream: %w", err)
	}

	d := &externalDecider{
		client:  client,
		queueID: queueID,
		ctx:     ctx,
		tracer:  otel.Tracer(observabilityScope),
		metrics: newDeciderMetrics(),
		stream:  stream,
	}
	d.streamCtx = spanCtx
	d.streamSpan = span
	// The stream's trace generation ends with the decider's shutdown.
	context.AfterFunc(ctx, d.endStreamSpan)
	return d, nil
}

// endStreamSpan ends the current stream generation's trace span, if any.
func (d *externalDecider) endStreamSpan() {
	d.mu.Lock()
	span := d.streamSpan
	d.streamSpan = nil
	d.mu.Unlock()
	if span != nil {
		span.End()
	}
}
