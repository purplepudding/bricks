package worker

import (
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/lib/clients/grpccli"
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
	"google.golang.org/grpc/test/bufconn"
)

// ---------------------------------------------------------------------------
// In-memory OTel harness: an SDK tracer that records every ended span and a
// manual metric reader, installed globally for the test and restored to
// no-ops on cleanup.
// ---------------------------------------------------------------------------

// memorySpanExporter records exported spans in memory so tests can assert on
// the worker's and decider's traces. The SDK's simple span processor (the
// WithSyncer pipeline) calls ExportSpans synchronously on every span end.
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
// reader. The global no-op providers are restored on cleanup so tests never
// leak providers into each other. Workers and deciders grab their tracer and
// meter at construction, so callers must install before constructing.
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

// spanAttr returns the value of a span attribute by key.
func spanAttr(s sdktrace.ReadOnlySpan, key string) (attribute.Value, bool) {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

// requireSpanAttr returns the value of a span attribute by key, failing the
// test when the attribute is absent.
func requireSpanAttr(t *testing.T, s sdktrace.ReadOnlySpan, key string) attribute.Value {
	t.Helper()
	v, ok := spanAttr(s, key)
	require.True(t, ok, "span %q has no attribute %q", s.Name(), key)
	return v
}

// hasSpanEvent reports whether a span recorded an event with the given name.
func hasSpanEvent(s sdktrace.ReadOnlySpan, name string) bool {
	for _, ev := range s.Events() {
		if ev.Name == name {
			return true
		}
	}
	return false
}

// findSpanEvent returns the first event with the given name.
func findSpanEvent(s sdktrace.ReadOnlySpan, name string) (sdktrace.Event, bool) {
	for _, ev := range s.Events() {
		if ev.Name == name {
			return ev, true
		}
	}
	return sdktrace.Event{}, false
}

// eventAttr returns the value of a span event attribute by key.
func eventAttr(ev sdktrace.Event, key string) (attribute.Value, bool) {
	for _, kv := range ev.Attributes {
		if string(kv.Key) == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

// collectMetrics reads the current cumulative snapshot from the manual
// reader. Collect appends into the passed value, so every read uses a fresh
// snapshot.
func collectMetrics(t *testing.T, reader *sdkmetric.ManualReader) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	return rm
}

// waitForMetrics polls the manual reader until cond accepts the cumulative
// snapshot and returns it. Metrics are recorded slightly after the bus
// signals, so tests poll rather than read once.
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

// counterSum returns the summed value of a counter's data points; zero when
// the instrument has not been recorded.
func counterSum(rm metricdata.ResourceMetrics, name string) int64 {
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

// float64HistogramCount returns the total count recorded by a float64
// histogram; zero when the instrument has not been recorded.
func float64HistogramCount(rm metricdata.ResourceMetrics, name string) uint64 {
	agg, ok := metricLookup(rm, name)
	if !ok {
		return 0
	}
	h, ok := agg.(metricdata.Histogram[float64])
	if !ok {
		return 0
	}
	var count uint64
	for _, dp := range h.DataPoints {
		count += dp.Count
	}
	return count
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

// int64HistogramCount returns the total count recorded by an int64 histogram;
// zero when the instrument has not been recorded.
func int64HistogramCount(rm metricdata.ResourceMetrics, name string) uint64 {
	agg, ok := metricLookup(rm, name)
	if !ok {
		return 0
	}
	h, ok := agg.(metricdata.Histogram[int64])
	if !ok {
		return 0
	}
	var count uint64
	for _, dp := range h.DataPoints {
		count += dp.Count
	}
	return count
}

// histogramCountByAttr returns the total count recorded by a histogram's
// (float64 or int64) data points carrying the given attribute key/value;
// zero when absent. The queue-attribution assertions use it: the key
// matchmaking metrics carry the queue they belong to.
func histogramCountByAttr(rm metricdata.ResourceMetrics, name string, key, want string) uint64 {
	agg, ok := metricLookup(rm, name)
	if !ok {
		return 0
	}
	var total uint64
	switch h := agg.(type) {
	case metricdata.Histogram[float64]:
		for _, dp := range h.DataPoints {
			if v, ok := dp.Attributes.Value(attribute.Key(key)); ok && v.AsString() == want {
				total += dp.Count
			}
		}
	case metricdata.Histogram[int64]:
		for _, dp := range h.DataPoints {
			if v, ok := dp.Attributes.Value(attribute.Key(key)); ok && v.AsString() == want {
				total += dp.Count
			}
		}
	}
	return total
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
// Decider instrumentation
// ---------------------------------------------------------------------------

// TestExternalDecider_SubmitAndPushSpans verifies the decider's traces: the
// submission is its own span with the contract payload out as attributes (the
// player's Address deliberately not traced) and the proposal back, every pool
// push is a span tagged with the version the service received, and the
// stream's trace generation ends with the decider.
func TestExternalDecider_SubmitAndPushSpans(t *testing.T) {
	exporter, _ := installSDKProviders(t)

	stub := newSyncPoolStub()
	conn := serveSyncStub(t, stub)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	decider, err := NewDeciderFromConn(ctx, conn, "testq")
	require.NoError(t, err)

	player := core.Player{
		ID:        "p1",
		Address:   "10.0.0.1:0",
		Latency:   20,
		Region:    "test",
		CreatedAt: time.Now(),
	}

	_, err = decider.Decide(ctx, player, &externalv1.MatchPool{Version: 2})
	require.NoError(t, err)

	// The pool push is traced with the version the service received.
	pushes := waitForSpans(t, exporter, "matchmaking.pool.push", 1, 2*time.Second)
	assert.Equal(t, int64(2), requireSpanAttr(t, pushes[0], "matchmaking.sync.pool_version").AsInt64())

	// The submission is its own span: the contract payload goes out as
	// attributes and the proposal comes back tagged.
	submits := waitForSpans(t, exporter, "matchmaking.external.submit", 1, 2*time.Second)
	submit := submits[0]
	assert.Equal(t, "p1", requireSpanAttr(t, submit, "matchmaking.player.id").AsString())
	assert.Equal(t, "test", requireSpanAttr(t, submit, "matchmaking.player.region").AsString())
	assert.Equal(t, int64(20), requireSpanAttr(t, submit, "matchmaking.player.latency_ms").AsInt64())
	assert.Equal(t, player.CreatedAt.UnixMilli(), requireSpanAttr(t, submit, "matchmaking.player.queued_at_unix_ms").AsInt64())
	assert.Equal(t, "stub-match", requireSpanAttr(t, submit, "matchmaking.match.id").AsString())
	assert.Equal(t, int64(1), requireSpanAttr(t, submit, "matchmaking.match.placement_count").AsInt64())
	// The player's Address — a contact string — is deliberately not traced.
	_, leaked := spanAttr(submit, "matchmaking.player.address")
	assert.False(t, leaked, "the player's Address must not be traced")

	// Cancelling the decider ends the stream's trace generation.
	cancel()
	waitForSpans(t, exporter, "matchmaking.pool.sync", 1, 2*time.Second)
}

// flakySubmitStub fails its first submission and answers every one after: a
// failed external call is recorded without breaking the tracing of the
// decisions that follow.
type flakySubmitStub struct {
	*syncPoolStub

	mu                sync.Mutex
	failuresRemaining int
}

func (s *flakySubmitStub) SubmitPlayer(ctx context.Context, req *externalv1.SubmitPlayerRequest) (*externalv1.SubmitPlayerResponse, error) {
	s.mu.Lock()
	remaining := s.failuresRemaining
	s.failuresRemaining--
	s.mu.Unlock()
	if remaining > 0 {
		return nil, status.Error(grpcCodes.Unavailable, "stub: transient failure")
	}
	return s.syncPoolStub.SubmitPlayer(ctx, req)
}

// TestExternalDecider_SubmitFailureTracedAndCounted verifies a failed
// submission is recorded on its span (error status) and counted in
// external.call_errors by rpc, without breaking the tracing of subsequent
// decisions.
func TestExternalDecider_SubmitFailureTracedAndCounted(t *testing.T) {
	exporter, reader := installSDKProviders(t)

	stub := &flakySubmitStub{syncPoolStub: newSyncPoolStub(), failuresRemaining: 1}
	conn := serveSyncStub(t, stub)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	decider, err := NewDeciderFromConn(ctx, conn, "testq")
	require.NoError(t, err)

	player := core.Player{ID: "p1", Address: "10.0.0.1:0", Latency: 20, Region: "test", CreatedAt: time.Now()}

	_, err = decider.Decide(ctx, player, &externalv1.MatchPool{})
	require.Error(t, err)

	// The failed submission carries an error status...
	submits := waitForSpans(t, exporter, "matchmaking.external.submit", 1, 2*time.Second)
	assert.Equal(t, codes.Error, submits[0].Status().Code)

	// ...and the failure is counted by rpc, attributed to the queue the
	// decider serves.
	rm := waitForMetrics(t, reader, func(rm metricdata.ResourceMetrics) bool {
		return counterValue(rm, "bricks.matchmaking.external.call_errors", "rpc", rpcSubmit) >= 1
	}, 2*time.Second)
	assert.Equal(t, int64(1), counterValue(rm, "bricks.matchmaking.external.call_errors", "rpc", rpcSubmit))
	assert.Equal(t, int64(1), counterValue(rm, "bricks.matchmaking.external.call_errors", "queue", "testq"),
		"external-call failures are attributable to the queue")

	// A subsequent decision succeeds and is still traced: one failed call
	// never breaks the tracing of what follows.
	_, err = decider.Decide(ctx, player, &externalv1.MatchPool{})
	require.NoError(t, err)
	submits = waitForSpans(t, exporter, "matchmaking.external.submit", 2, 2*time.Second)
	assert.Equal(t, codes.Unset, submits[1].Status().Code)
	assert.Equal(t, "stub-match", requireSpanAttr(t, submits[1], "matchmaking.match.id").AsString())
}

// TestExternalDecider_StreamBreakSpanEvents verifies the sync stream's traces
// across a server restart: the break is recorded on the broken generation's
// span (error status, failed sync counted), the healed generation is traced
// as a fresh span carrying the reconnect and resync events, and the resync is
// tagged with the version it re-pushed.
func TestExternalDecider_StreamBreakSpanEvents(t *testing.T) {
	exporter, reader := installSDKProviders(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var target atomic.Pointer[bufconn.Listener]

	first := newSyncPoolStub()
	lis1 := bufconn.Listen(1024 * 1024)
	target.Store(lis1)
	srv1 := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(srv1, first)
	go func() { _ = srv1.Serve(lis1) }()

	conn, err := dialTarget(&target)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	decider, err := NewDeciderFromConn(ctx, conn, "testq")
	require.NoError(t, err)

	player := core.Player{ID: "p1", Address: "10.0.0.1:0", Latency: 20, Region: "test", CreatedAt: time.Now()}

	// Version 1 flows to the first server and is applied — the restart
	// happens only after a confirmed push.
	_, err = decider.Decide(ctx, player, &externalv1.MatchPool{Version: 1})
	require.NoError(t, err)
	select {
	case v := <-first.pushed:
		require.Equal(t, uint64(1), v)
	case <-time.After(2 * time.Second):
		t.Fatal("pool version 1 was not pushed to the first server")
	}

	// Restart behind the same dial address (as in the recovery test): the
	// in-flight stream dies with the first server.
	srv1.Stop()
	second := newSyncPoolStub()
	lis2 := bufconn.Listen(1024 * 1024)
	target.Store(lis2)
	srv2 := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(srv2, second)
	go func() { _ = srv2.Serve(lis2) }()
	t.Cleanup(func() { srv2.GracefulStop() })
	time.Sleep(100 * time.Millisecond)

	// Decide through the outage: the first push after the break fails, the
	// broken generation's span ends with the error, and healing starts.
	for v := uint64(2); v <= 4; v++ {
		_, _ = decider.Decide(ctx, player, &externalv1.MatchPool{Version: v})
	}

	// Recovery lands: the resync re-pushes a snapshot recorded during the
	// outage.
	select {
	case v := <-second.pushed:
		require.GreaterOrEqual(t, v, uint64(2))
	case <-time.After(5 * time.Second):
		t.Fatal("decider did not recover the sync stream after the restart")
	}

	// The break is recorded on the first generation's span, and the failed
	// sync is counted.
	broken := waitForSpans(t, exporter, "matchmaking.pool.sync", 1, 2*time.Second)
	assert.Equal(t, codes.Error, broken[0].Status().Code)
	rm := waitForMetrics(t, reader, func(rm metricdata.ResourceMetrics) bool {
		return counterValue(rm, "bricks.matchmaking.external.call_errors", "rpc", rpcSync) >= 1
	}, 2*time.Second)
	assert.GreaterOrEqual(t, counterValue(rm, "bricks.matchmaking.external.call_errors", "rpc", rpcSync), int64(1))

	// Shut the decider down so the healed generation's span ends, then find
	// it among the generation traces (a healing attempt that failed to open
	// is traced as its own ended generation; the healed one carries the
	// reconnect event).
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	var healed sdktrace.ReadOnlySpan
	for healed == nil && time.Now().Before(deadline) {
		for _, s := range exporter.Find("matchmaking.pool.sync") {
			if hasSpanEvent(s, "pool sync stream reconnected") {
				healed = s
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.NotNil(t, healed, "no healed stream generation was traced")

	// The healed generation records the resync, tagged with the version it
	// re-pushed: at least a version from the outage window.
	resync, ok := findSpanEvent(healed, "pool resynced")
	require.True(t, ok, "the healed generation must record the resync")
	v, ok := eventAttr(resync, "matchmaking.sync.pool_version")
	require.True(t, ok, "the resync event must carry the re-pushed version")
	assert.GreaterOrEqual(t, v.AsInt64(), int64(2), "the resync must carry an outage-window version")
}

// ---------------------------------------------------------------------------
// Worker instrumentation
// ---------------------------------------------------------------------------

// TestWorker_DecisionSpanAndMatchMetrics runs a full match cycle through the
// worker with the external seam active and reads back the decision trace and
// the match-cycle metrics: decision spans with outcomes, submission and push
// child spans, matched players, time-to-match, decision duration, and pool
// version lag recorded at decision time.
func TestWorker_DecisionSpanAndMatchMetrics(t *testing.T) {
	exporter, reader := installSDKProviders(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stub := newSyncPoolStub()
	conn := serveSyncStub(t, stub)
	decider, err := NewDeciderFromConn(ctx, conn, "testq")
	require.NoError(t, err)

	bus := &fakeBus{
		players:   make(chan core.Player, 2),
		published: make(chan core.Match, 2),
	}
	// MatchSize 1: each accepted proposal publishes immediately, so the
	// bus's publish is a clean signal that the player is fully seated.
	// The worker serves the "testq" queue: its metrics are attributable to it.
	w := NewWorker(bus, decider, WorkerConfig{QueueID: "testq", MatchSize: 1, Concurrency: 1})

	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	// Player 1: the pool starts at version 0 (nothing pushed yet, no lag);
	// the decision is accepted and published.
	bus.players <- core.Player{ID: "p1", State: core.PlayerWaiting, CreatedAt: time.Now().Add(-10 * time.Second)}
	select {
	case match := <-bus.published:
		require.Len(t, match.Players(), 1)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not publish the first player")
	}

	// Let the post-acceptance pool refresh land so the worker's version
	// advance is visible to the next decision.
	time.Sleep(100 * time.Millisecond)

	// Player 2: the worker's view has advanced (version 1) while the
	// decider has pushed nothing yet — the decision records a non-zero
	// version lag and pushes the pool on the sync stream.
	bus.players <- core.Player{ID: "p2", State: core.PlayerWaiting, CreatedAt: time.Now().Add(-10 * time.Second)}
	select {
	case match := <-bus.published:
		require.Len(t, match.Players(), 1)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not publish the second player")
	}

	// Every decision is traced with its outcome; the external delegation
	// runs under it.
	decide := waitForSpans(t, exporter, "matchmaking.decide", 2, 2*time.Second)
	for _, s := range decide {
		assert.Equal(t, "accepted", requireSpanAttr(t, s, "matchmaking.decision.outcome").AsString())
	}

	// The submission and the pool push are traced: the push carries the
	// version the service received.
	waitForSpans(t, exporter, "matchmaking.external.submit", 2, 2*time.Second)
	pushes := waitForSpans(t, exporter, "matchmaking.pool.push", 1, 2*time.Second)
	assert.Equal(t, int64(1), requireSpanAttr(t, pushes[0], "matchmaking.sync.pool_version").AsInt64())

	// The match-cycle metrics: every seated player is matched and counted,
	// the enqueue-to-publish wait is recorded, the decision round-trip is
	// timed, and the pool version lag was recorded at decision time through
	// the external seam — every emission attributable to the worker's queue.
	rm := waitForMetrics(t, reader, func(rm metricdata.ResourceMetrics) bool {
		return counterSum(rm, "bricks.matchmaking.players.matched") == 2 &&
			float64HistogramCount(rm, "bricks.matchmaking.time_to_match") == 2 &&
			float64HistogramCount(rm, "bricks.matchmaking.decision.duration") == 2 &&
			int64HistogramCount(rm, "bricks.matchmaking.pool.version_lag") == 2
	}, 2*time.Second)
	assert.Equal(t, int64(2), counterSum(rm, "bricks.matchmaking.players.matched"))
	assert.Equal(t, int64(2), counterValue(rm, "bricks.matchmaking.players.matched", "queue", "testq"),
		"the matched counter is attributable to the queue")
	count, sum := float64HistogramStats(rm, "bricks.matchmaking.time_to_match")
	assert.Equal(t, uint64(2), count)
	assert.Greater(t, sum, 0.0, "enqueue-to-publish wait must be positive")
	assert.Equal(t, uint64(2), float64HistogramCount(rm, "bricks.matchmaking.decision.duration"))
	assert.Equal(t, uint64(2), int64HistogramCount(rm, "bricks.matchmaking.pool.version_lag"))
	assert.Equal(t, uint64(2), histogramCountByAttr(rm, "bricks.matchmaking.time_to_match", "queue", "testq"),
		"time to match is attributable to the queue")
	assert.Equal(t, uint64(2), histogramCountByAttr(rm, "bricks.matchmaking.decision.duration", "queue", "testq"),
		"decision latency is attributable to the queue")
	assert.Equal(t, uint64(2), histogramCountByAttr(rm, "bricks.matchmaking.pool.version_lag", "queue", "testq"),
		"pool version lag is attributable to the queue")

	cancel()
	<-done
}

// TestWorker_RejectionSpanAndCounter verifies the guardrail rejection path
// end to end: a proposal that does not seat its subject is rejected, the
// rejection is counted by reason on the OTel counter (mirroring the
// in-process map's increment point), and the decision's span records the
// outcome. The local decider reports no pushed version, so the worker still
// records the (zero) lag at decision time.
func TestWorker_RejectionSpanAndCounter(t *testing.T) {
	exporter, reader := installSDKProviders(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:   make(chan core.Player, 2),
		published: make(chan core.Match, 1),
	}
	// The proposal seats someone other than the player it was made for:
	// the guardrail rejects it (not_seated) and the player is re-enqueued
	// under the retry semantics.
	decider := deciderFunc(func(_ context.Context, _ core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		return &externalv1.ProposedMatchUpdate{
			Placements: []*externalv1.PlayerPlacement{{PlayerId: "someone-else"}},
		}, nil
	})
	w := NewWorker(bus, decider, WorkerConfig{QueueID: "testq", MatchSize: 2, Concurrency: 1, MaxRetries: 1})

	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	bus.players <- core.Player{ID: "player-1", State: core.PlayerWaiting}

	// MaxRetries=1: the player is re-enqueued once, rejected again, then
	// dropped as timed out — two rejections, one re-enqueue.
	require.Eventually(t, func() bool {
		return w.RejectionsByReason()["not_seated"] == 2
	}, 2*time.Second, 10*time.Millisecond)

	// The rejection is counted by reason and traced with its outcome; the
	// counter emission is attributable to the worker's queue.
	rm := waitForMetrics(t, reader, func(rm metricdata.ResourceMetrics) bool {
		return counterValue(rm, "bricks.matchmaking.guardrail.rejections", "reason", reasonNotSeated) >= 2
	}, 2*time.Second)
	assert.Equal(t, int64(2), counterValue(rm, "bricks.matchmaking.guardrail.rejections", "reason", reasonNotSeated))
	assert.Equal(t, int64(2), counterValue(rm, "bricks.matchmaking.guardrail.rejections", "queue", "testq"),
		"guardrail rejections are attributable to the queue")

	rejected := waitForSpans(t, exporter, "matchmaking.decide", 2, 2*time.Second)
	for _, s := range rejected {
		assert.Equal(t, "rejected:"+reasonNotSeated, requireSpanAttr(t, s, "matchmaking.decision.outcome").AsString())
	}

	// The non-reporting decider still records the lag (zero) at decision
	// time.
	assert.GreaterOrEqual(t, int64HistogramCount(rm, "bricks.matchmaking.pool.version_lag"), uint64(2))

	// The rejected player is returned to the queue; nothing publishes.
	requeued := bus.RequeuedPlayers()
	require.Len(t, requeued, 1)
	assert.Equal(t, "player-1", requeued[0].ID)
	select {
	case match := <-bus.published:
		t.Fatalf("a rejected player must not be published: %v", match)
	default:
	}

	cancel()
	<-done
}

// ---------------------------------------------------------------------------
// Trace-context propagation
// ---------------------------------------------------------------------------

// metadataStub records the incoming metadata of every RPC so tests can
// assert W3C trace-context propagation.
type metadataStub struct {
	*syncPoolStub

	mu       sync.Mutex
	submitMD metadata.MD
	streamMD metadata.MD
}

func (s *metadataStub) SubmitPlayer(ctx context.Context, req *externalv1.SubmitPlayerRequest) (*externalv1.SubmitPlayerResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	s.submitMD = md
	s.mu.Unlock()
	return s.syncPoolStub.SubmitPlayer(ctx, req)
}

func (s *metadataStub) SyncPool(stream grpc.ClientStreamingServer[externalv1.SyncPoolRequest, externalv1.SyncPoolResponse]) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	s.mu.Lock()
	s.streamMD = md
	s.mu.Unlock()
	return s.syncPoolStub.SyncPool(stream)
}

// submitTraceparent returns the traceparent the last submission carried.
func (s *metadataStub) submitTraceparent() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tp, ok := s.submitMD["traceparent"]; ok && len(tp) > 0 {
		return tp[0]
	}
	return ""
}

// streamTraceparent returns the traceparent the sync stream carried.
func (s *metadataStub) streamTraceparent() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tp, ok := s.streamMD["traceparent"]; ok && len(tp) > 0 {
		return tp[0]
	}
	return ""
}

// TestExternalCallTraceContextPropagation verifies the external calls carry
// the worker's W3C trace context: both RPCs — the unary submission and the
// client-streaming pool sync — arrive with a traceparent, and each RPC's
// trace id is the trace of the decider span that issued it (the submission
// from its submit span, the stream from its generation span).
func TestExternalCallTraceContextPropagation(t *testing.T) {
	// A valid tracer provider is a prerequisite: the propagator injects a
	// traceparent only for a valid span context, so the no-op default would
	// carry nothing.
	exporter, _ := installSDKProviders(t)

	lis := bufconn.Listen(1024 * 1024)
	stub := &metadataStub{syncPoolStub: newSyncPoolStub()}
	srv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(srv, stub)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() { srv.GracefulStop() })

	// Dial with the production client options (grpccli) over bufconn: the
	// OTel tracing interceptor injects W3C trace context on every RPC.
	conn, err := grpc.NewClient("passthrough:///bufnet",
		append(grpccli.DialOpts(),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return lis.DialContext(ctx)
			}))...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Opening the decider opens the pool sync stream: the stream arrives
	// with the trace context of its generation span.
	decider, err := NewDeciderFromConn(ctx, conn, "testq")
	require.NoError(t, err)

	player := core.Player{ID: "p1", Region: "test", CreatedAt: time.Now()}
	_, err = decider.Decide(ctx, player, &externalv1.MatchPool{Version: 1})
	require.NoError(t, err)

	// Both RPCs carry a W3C traceparent.
	require.Eventually(t, func() bool {
		return stub.submitTraceparent() != "" && stub.streamTraceparent() != ""
	}, 2*time.Second, 10*time.Millisecond)

	submitTP := stub.submitTraceparent()
	streamTP := stub.streamTraceparent()
	assert.True(t, strings.HasPrefix(submitTP, "00-"), "submission must carry a W3C traceparent: %q", submitTP)
	assert.True(t, strings.HasPrefix(streamTP, "00-"), "sync stream must carry a W3C traceparent: %q", streamTP)

	// The submission's trace id is the trace of the submit span that issued
	// it.
	submits := waitForSpans(t, exporter, "matchmaking.external.submit", 1, 2*time.Second)
	assert.Equal(t, traceIDFromTraceparent(submitTP), submits[0].SpanContext().TraceID().String())

	// The stream's trace id is the trace of its generation span: shut the
	// decider down so the generation ends, then compare.
	cancel()
	gen := waitForSpans(t, exporter, "matchmaking.pool.sync", 1, 2*time.Second)[0]
	assert.Equal(t, traceIDFromTraceparent(streamTP), gen.SpanContext().TraceID().String())
}
