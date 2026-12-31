package allocator

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	allocatorv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/allocator"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	grpcCodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// ---------------------------------------------------------------------------
// In-memory OTel harness: an SDK tracer that records every ended span and a
// manual metric reader, installed globally for the test and restored to
// no-ops on cleanup. Mirrors the matchmaking worker's harness: workers and
// allocators grab their tracer and meter at construction, so callers must
// install before constructing.
// ---------------------------------------------------------------------------

// memorySpanExporter records exported spans in memory so tests can assert on
// the allocator's traces.
type memorySpanExporter struct {
	mu    sync.Mutex
	spans []sdktrace.ReadOnlySpan
}

// ExportSpans implements sdktrace.SpanExporter.
func (e *memorySpanExporter) ExportSpans(_ context.Context, spans []sdktrace.ReadOnlySpan) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.spans = append(e.spans, spans...)
	return nil
}

// Shutdown implements sdktrace.SpanExporter.
func (e *memorySpanExporter) Shutdown(_ context.Context) error { return nil }

// Find returns every recorded span with the given name, in end order.
func (e *memorySpanExporter) Find(name string) []sdktrace.ReadOnlySpan {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []sdktrace.ReadOnlySpan
	for _, s := range e.spans {
		if s.Name() == name {
			out = append(out, s)
		}
	}
	return out
}

// installSDKProviders installs in-memory OTel providers globally: an SDK
// tracer recording every ended span into a collector and a manual metric
// reader. The global no-op providers are restored on cleanup.
func installSDKProviders(t *testing.T) (*memorySpanExporter, *sdkmetric.ManualReader) {
	t.Helper()

	collector := &memorySpanExporter{}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(collector))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)

	t.Cleanup(func() {
		otel.SetTracerProvider(tracenoop.NewTracerProvider())
		otel.SetMeterProvider(metricnoop.NewMeterProvider())
	})
	return collector, reader
}

// waitForSpans polls the collector until at least n spans with the given
// name have ended and been exported.
func waitForSpans(t *testing.T, exporter *memorySpanExporter, name string, n int, timeout time.Duration) []sdktrace.ReadOnlySpan {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		spans := exporter.Find(name)
		if len(spans) >= n {
			return spans
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("timed out waiting for %d %q span(s); %d recorded", n, name, len(spans))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// requireSpanAttr returns the value of a span attribute by key, failing the
// test when the attribute is absent.
func requireSpanAttr(t *testing.T, s sdktrace.ReadOnlySpan, key string) attribute.Value {
	t.Helper()
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value
		}
	}
	require.Failf(t, "span %q has no attribute %q", s.Name(), key)
	return attribute.Value{}
}

// collectMetrics reads the current cumulative snapshot from the manual
// reader.
func collectMetrics(t *testing.T, reader *sdkmetric.ManualReader) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	return rm
}

// waitForMetrics polls the manual reader until cond accepts the cumulative
// snapshot and returns it.
func waitForMetrics(t *testing.T, reader *sdkmetric.ManualReader, cond func(metricdata.ResourceMetrics) bool, timeout time.Duration) metricdata.ResourceMetrics {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		rm := collectMetrics(t, reader)
		if cond(rm) {
			return rm
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("metrics did not converge within %s", timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// metricLookup finds an instrument's aggregation by name.
func metricLookup(rm metricdata.ResourceMetrics, name string) (metricdata.Aggregation, bool) {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m.Data, true
			}
		}
	}
	return nil, false
}

// sumValue returns the summed value of a counter or up-down counter's data
// points; zero when the instrument has not been recorded.
func sumValue(rm metricdata.ResourceMetrics, name string) int64 {
	agg, ok := metricLookup(rm, name)
	if !ok {
		return 0
	}
	sum, ok := agg.(metricdata.Sum[int64])
	if !ok {
		return 0
	}
	var total int64
	for _, dp := range sum.DataPoints {
		total += dp.Value
	}
	return total
}

// counterValue returns the value of the counter's data point carrying the
// given attribute key/value; zero when absent.
func counterValue(rm metricdata.ResourceMetrics, name, key, want string) int64 {
	agg, ok := metricLookup(rm, name)
	if !ok {
		return 0
	}
	sum, ok := agg.(metricdata.Sum[int64])
	if !ok {
		return 0
	}
	for _, dp := range sum.DataPoints {
		if v, ok := dp.Attributes.Value(attribute.Key(key)); ok && v.AsString() == want {
			return dp.Value
		}
	}
	return 0
}

// float64HistogramStats returns the count and sum of a float64 histogram;
// zeros when the instrument has not been recorded.
func float64HistogramStats(rm metricdata.ResourceMetrics, name string) (uint64, float64) {
	agg, ok := metricLookup(rm, name)
	if !ok {
		return 0, 0
	}
	h, ok := agg.(metricdata.Histogram[float64])
	if !ok {
		return 0, 0
	}
	var count uint64
	var sum float64
	for _, dp := range h.DataPoints {
		count += dp.Count
		sum += dp.Sum
	}
	return count, sum
}

// traceIDFromTraceparent extracts the trace id from a W3C traceparent header
// (version-trace-id-parent-id-flags).
func traceIDFromTraceparent(tp string) string {
	parts := strings.Split(tp, "-")
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}

// ---------------------------------------------------------------------------
// Stubs
// ---------------------------------------------------------------------------

// metadataAllocator records the incoming metadata of every RPC so tests can
// assert W3C trace-context propagation, and answers every allocation.
type metadataAllocator struct {
	allocatorv1.UnimplementedServerAllocatorServiceServer

	mu sync.Mutex
	md metadata.MD
}

func (s *metadataAllocator) AllocateServer(ctx context.Context, req *allocatorv1.AllocateServerRequest) (*allocatorv1.AllocateServerResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	s.md = md
	s.mu.Unlock()
	return &allocatorv1.AllocateServerResponse{
		MatchId: req.GetMatchId(),
		Server:  &allocatorv1.Server{Name: "server-a", Address: "10.0.0.1:7777"},
	}, nil
}

// traceparent returns the traceparent the last call carried.
func (s *metadataAllocator) traceparent() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tp, ok := s.md["traceparent"]; ok && len(tp) > 0 {
		return tp[0]
	}
	return ""
}

// selectiveAllocator fails for the matches named in its failFor set and
// answers every other one.
type selectiveAllocator struct {
	mu      sync.Mutex
	failFor map[string]bool
}

func (a *selectiveAllocator) AllocateServer(_ context.Context, match core.Match) (core.Server, error) {
	a.mu.Lock()
	fail := a.failFor[match.MatchId]
	a.mu.Unlock()
	if fail {
		return core.Server{}, assert.AnError
	}
	return core.Server{Name: "server-a", Address: "10.0.0.1:7777"}, nil
}

// flakyServer fails its first allocation and answers every one after: a
// failed external call is recorded without breaking the tracing of the
// allocations that follow.
type flakyServer struct {
	allocatorv1.UnimplementedServerAllocatorServiceServer

	mu                sync.Mutex
	failuresRemaining int
}

func (s *flakyServer) AllocateServer(_ context.Context, req *allocatorv1.AllocateServerRequest) (*allocatorv1.AllocateServerResponse, error) {
	s.mu.Lock()
	remaining := s.failuresRemaining
	s.failuresRemaining--
	s.mu.Unlock()
	if remaining > 0 {
		return nil, status.Error(grpcCodes.Unavailable, "stub: transient failure")
	}
	return &allocatorv1.AllocateServerResponse{
		MatchId: req.GetMatchId(),
		Server:  &allocatorv1.Server{Name: "server-a", Address: "10.0.0.1:7777"},
	}, nil
}

// alwaysFailingServer rejects every allocation: the worker's retry cap
// exhausts against it and the match dissolves — the dissolution path's
// end-to-end observability rig through the real gRPC seam.
type alwaysFailingServer struct {
	allocatorv1.UnimplementedServerAllocatorServiceServer
}

func (s *alwaysFailingServer) AllocateServer(_ context.Context, req *allocatorv1.AllocateServerRequest) (*allocatorv1.AllocateServerResponse, error) {
	return nil, status.Error(grpcCodes.Unavailable, "stub: no endpoints configured")
}

// ---------------------------------------------------------------------------
// Instrumentation
// ---------------------------------------------------------------------------

// TestAllocator_CallSpanAndMetrics verifies the allocation call's traces and
// metrics: one span per call carrying the match id and seated-player count
// out and the allocated server name back, and the call round-trip timed on
// the allocation.duration histogram.
func TestAllocator_CallSpanAndMetrics(t *testing.T) {
	exporter, reader := installSDKProviders(t)

	srv := grpc.NewServer()
	alloc := &metadataAllocator{}
	allocatorv1.RegisterServerAllocatorServiceServer(srv, alloc)

	allocator := NewAllocatorFromConn(newBufconnConn(t, srv))

	match := core.Match{
		MatchId: "m1",
		Teams: []core.TeamSeats{{Players: []core.Player{
			{ID: "p1"}, {ID: "p2"},
		}}},
	}
	server, err := allocator.AllocateServer(testContext(t), match)
	require.NoError(t, err)
	assert.Equal(t, "server-a", server.Name)

	spans := waitForSpans(t, exporter, "matchmaking.external.allocate", 1, 2*time.Second)
	span := spans[0]
	assert.Equal(t, "m1", requireSpanAttr(t, span, "matchmaking.match.id").AsString())
	assert.Equal(t, int64(2), requireSpanAttr(t, span, "matchmaking.match.player_count").AsInt64())
	assert.Equal(t, "server-a", requireSpanAttr(t, span, "matchmaking.server.name").AsString())
	assert.Equal(t, codes.Unset, span.Status().Code)

	// The successful call is timed; no failures were recorded.
	rm := waitForMetrics(t, reader, func(rm metricdata.ResourceMetrics) bool {
		count, _ := float64HistogramStats(rm, "bricks.matchmaking.allocation.duration")
		return count >= 1
	}, 2*time.Second)
	count, _ := float64HistogramStats(rm, "bricks.matchmaking.allocation.duration")
	assert.Equal(t, uint64(1), count)
	assert.Equal(t, int64(0), counterValue(rm, "bricks.matchmaking.external.call_errors", "rpc", rpcAllocate))
}

// TestAllocator_CallFailureTracedAndCounted verifies a failed call is
// recorded on its span (error status) and counted in external.call_errors
// by rpc, without breaking the tracing of the allocations that follow.
func TestAllocator_CallFailureTracedAndCounted(t *testing.T) {
	exporter, reader := installSDKProviders(t)

	srv := grpc.NewServer()
	stub := &flakyServer{failuresRemaining: 1}
	allocatorv1.RegisterServerAllocatorServiceServer(srv, stub)

	allocator := NewAllocatorFromConn(newBufconnConn(t, srv))
	match := core.Match{MatchId: "m1", Teams: []core.TeamSeats{{Players: []core.Player{{ID: "p1"}}}}}

	_, err := allocator.AllocateServer(testContext(t), match)
	require.Error(t, err)

	// The failed call carries an error status...
	spans := waitForSpans(t, exporter, "matchmaking.external.allocate", 1, 2*time.Second)
	assert.Equal(t, codes.Error, spans[0].Status().Code)

	// ...and the failure is counted by rpc.
	rm := waitForMetrics(t, reader, func(rm metricdata.ResourceMetrics) bool {
		return counterValue(rm, "bricks.matchmaking.external.call_errors", "rpc", rpcAllocate) >= 1
	}, 2*time.Second)
	assert.Equal(t, int64(1), counterValue(rm, "bricks.matchmaking.external.call_errors", "rpc", rpcAllocate))

	// A subsequent call succeeds and is still traced: one failed call never
	// breaks the tracing of what follows.
	_, err = allocator.AllocateServer(testContext(t), match)
	require.NoError(t, err)
	spans = waitForSpans(t, exporter, "matchmaking.external.allocate", 2, 2*time.Second)
	assert.Equal(t, codes.Unset, spans[1].Status().Code)
}

// TestAllocator_DissolveSpanAndMetrics verifies the dissolution path's
// traces and metrics: the dissolved match is named on its span, counted on
// matches.dissolved, and the in-flight backlog returns to zero once the
// match's allocation has resolved.
func TestAllocator_DissolveSpanAndMetrics(t *testing.T) {
	exporter, reader := installSDKProviders(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The allocator rejects every call: the seam's retry cap exhausts and
	// the match dissolves — the whole chain (failed calls counted by rpc,
	// dissolve traced by name, backlog drained) runs end to end.
	srv := grpc.NewServer()
	allocatorv1.RegisterServerAllocatorServiceServer(srv, &alwaysFailingServer{})
	alloc := NewAllocatorFromConn(newBufconnConn(t, srv))

	bus := &fakeBus{
		players:     make(chan core.Player, 4),
		published:   make(chan core.Match, 4),
		allocations: make(chan core.Match, 4),
		dissolved:   make(chan core.Match, 4),
	}
	w := NewAllocatorWorker(bus, alloc, AllocatorWorkerConfig{Concurrency: 1})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	bus.allocations <- seatedMatch("m1", "p1", "p2")

	// The dissolution resolves the match: the event arrives, the match is
	// traced by name, counted, and the backlog drains.
	select {
	case match := <-bus.dissolved:
		assert.Equal(t, "m1", match.MatchId)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the dissolution")
	}

	// Every attempt failed through the seam: the initial call plus the
	// bounded retries, each traced with an error status and counted by rpc.
	allocates := waitForSpans(t, exporter, "matchmaking.external.allocate", defaultAllocationRetries+1, 2*time.Second)
	for _, s := range allocates {
		assert.Equal(t, codes.Error, s.Status().Code)
	}

	dissolves := waitForSpans(t, exporter, "matchmaking.allocate.dissolve", 1, 2*time.Second)
	assert.Equal(t, "m1", requireSpanAttr(t, dissolves[0], "matchmaking.match.id").AsString())

	rm := waitForMetrics(t, reader, func(rm metricdata.ResourceMetrics) bool {
		return sumValue(rm, "bricks.matchmaking.matches.dissolved") >= 1 &&
			sumValue(rm, "bricks.matchmaking.allocation.in_flight") == 0
	}, 2*time.Second)
	assert.Equal(t, int64(1), sumValue(rm, "bricks.matchmaking.matches.dissolved"))
	assert.Equal(t, int64(0), sumValue(rm, "bricks.matchmaking.allocation.in_flight"))

	// Every failed call was counted by rpc.
	assert.Equal(t, int64(defaultAllocationRetries+1),
		counterValue(rm, "bricks.matchmaking.external.call_errors", "rpc", rpcAllocate))

	cancel()
	<-done
}

// TestAllocatorCallTraceContextPropagation verifies the allocation calls
// carry Bricks' W3C trace context: the call arrives with a traceparent whose
// trace id is the trace of the allocate span that issued it, so the external
// service can correlate its allocation spans with Bricks' trace of the match.
func TestAllocatorCallTraceContextPropagation(t *testing.T) {
	// A valid tracer provider is a prerequisite: the propagator injects a
	// traceparent only for a valid span context.
	exporter, _ := installSDKProviders(t)

	srv := grpc.NewServer()
	stub := &metadataAllocator{}
	allocatorv1.RegisterServerAllocatorServiceServer(srv, stub)

	// Dial with the production client options (grpccli) over bufconn: the
	// OTel tracing interceptor injects W3C trace context on every RPC.
	allocator := NewAllocatorFromConn(newBufconnConn(t, srv))

	match := core.Match{MatchId: "m1", Teams: []core.TeamSeats{{Players: []core.Player{{ID: "p1"}}}}}
	_, err := allocator.AllocateServer(testContext(t), match)
	require.NoError(t, err)

	// The call carries a W3C traceparent.
	require.Eventually(t, func() bool {
		return stub.traceparent() != ""
	}, 2*time.Second, 10*time.Millisecond)

	tp := stub.traceparent()
	assert.True(t, strings.HasPrefix(tp, "00-"), "call must carry a W3C traceparent: %q", tp)

	// The call's trace id is the trace of the allocate span that issued it.
	spans := waitForSpans(t, exporter, "matchmaking.external.allocate", 1, 2*time.Second)
	assert.Equal(t, traceIDFromTraceparent(tp), spans[0].SpanContext().TraceID().String())
}

// TestAllocator_NoOpInstrumentationByDefault verifies the export-disabled
// mode: with no OTel provider installed — the global no-op default — a full
// allocation cycle and a dissolution run through the same code paths and
// produce the same bus outcomes; the instrumentation costs nothing and
// changes nothing.
func TestAllocator_NoOpInstrumentationByDefault(t *testing.T) {
	// No installSDKProviders here: the global providers are the no-op
	// defaults, exactly as in a deployment with export disabled.
	before := otel.GetTracerProvider()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:     make(chan core.Player, 4),
		published:   make(chan core.Match, 4),
		allocations: make(chan core.Match, 4),
		dissolved:   make(chan core.Match, 4),
	}

	// m1 allocates normally; m2's allocator never answers, so its retry cap
	// exhausts and the match dissolves — both paths under no-op
	// instrumentation.
	w := NewAllocatorWorker(bus, &selectiveAllocator{failFor: map[string]bool{"m2": true}}, AllocatorWorkerConfig{Concurrency: 1})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	// Allocation publishes with its server.
	bus.allocations <- seatedMatch("m1", "p1", "p2")
	select {
	case match := <-bus.published:
		assert.Equal(t, "server-a", match.Server.Name)
	case <-time.After(2 * time.Second):
		t.Fatal("allocation did not publish under no-op instrumentation")
	}

	// A never-answering allocator still dissolves its match.
	bus.allocations <- seatedMatch("m2", "p3")
	select {
	case match := <-bus.dissolved:
		assert.Equal(t, "m2", match.MatchId)
	case <-time.After(2 * time.Second):
		t.Fatal("dissolution did not run under no-op instrumentation")
	}

	assert.Equal(t, before, otel.GetTracerProvider(), "no provider was installed")

	cancel()
	<-done
}
