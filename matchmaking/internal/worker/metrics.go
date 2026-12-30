package worker

import (
	"log/slog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
)

// observabilityScope is the OTel instrumentation scope shared by the
// worker's tracing and metrics. When no provider is installed (export
// disabled), every instrument below is a no-op and the recording paths cost
// nothing.
const observabilityScope = "matchmaking-worker"

// Histogram bucket boundaries, sized to the ranges the benchmark measured:
// decision round-trips cluster at single-digit milliseconds, delay profiles
// push p95/p99 into the hundreds of milliseconds, and a backlogged queue
// reaches tens of seconds.
var (
	latencyBoundaries    = []float64{0.5, 1, 2.5, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000}
	decisionBoundaries   = []float64{0.5, 1, 2.5, 5, 10, 25, 50, 100, 250, 500, 1000, 2500}
	versionLagBoundaries = []float64{0, 1, 2, 5, 10, 20, 50, 100}
)

// RPC tag values for the external.call_errors counter.
const (
	rpcSubmit = "submit"
	rpcSync   = "sync"
)

// workerMetrics holds the OTel instruments the worker records around the
// decision flow (change design D5): matched players, enqueue-to-publish
// latency, guardrail rejections by reason, pool version lag at decision
// time, and decider round-trip latency.
type workerMetrics struct {
	matched     metric.Int64Counter     // bricks.matchmaking.players.matched
	timeToMatch metric.Float64Histogram // bricks.matchmaking.time_to_match (ms)
	rejections  metric.Int64Counter     // bricks.matchmaking.guardrail.rejections (reason)
	versionLag  metric.Int64Histogram   // bricks.matchmaking.pool.version_lag
	duration    metric.Float64Histogram // bricks.matchmaking.decision.duration (ms)
}

// newWorkerMetrics registers the worker's instruments on the global meter.
// With no provider installed the instruments are no-ops.
func newWorkerMetrics() workerMetrics {
	m := otel.Meter(observabilityScope)
	return workerMetrics{
		matched: counter(m, "bricks.matchmaking.players.matched",
			"Players seated into a published match."),
		timeToMatch: float64Histogram(m, "bricks.matchmaking.time_to_match",
			"Time from enqueue to published match, in milliseconds.", "ms", latencyBoundaries),
		rejections: counter(m, "bricks.matchmaking.guardrail.rejections",
			"Proposals rejected by the guardrail, counted by reason."),
		versionLag: int64Histogram(m, "bricks.matchmaking.pool.version_lag",
			"Pool versions between the worker's view and the version the decider last pushed, recorded at decision time.", "1", versionLagBoundaries),
		duration: float64Histogram(m, "bricks.matchmaking.decision.duration",
			"External decider round-trip latency, in milliseconds.", "ms", decisionBoundaries),
	}
}

// deciderMetrics holds the OTel instruments the external decider records:
// external-call failures by RPC (submit/sync).
type deciderMetrics struct {
	callErrors metric.Int64Counter // bricks.matchmaking.external.call_errors (rpc)
}

// newDeciderMetrics registers the decider's instruments on the global meter.
// With no provider installed the instruments are no-ops.
func newDeciderMetrics() deciderMetrics {
	m := otel.Meter(observabilityScope)
	return deciderMetrics{
		callErrors: counter(m, "bricks.matchmaking.external.call_errors",
			"External matchmaking call failures, counted by RPC."),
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
		c, _ = metricnoop.NewMeterProvider().Meter(observabilityScope).Int64Counter(name)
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
		h, _ = metricnoop.NewMeterProvider().Meter(observabilityScope).Float64Histogram(name)
	}
	return h
}

func int64Histogram(m metric.Meter, name, description, unit string, bounds []float64) metric.Int64Histogram {
	h, err := m.Int64Histogram(name,
		metric.WithDescription(description),
		metric.WithUnit(unit),
		metric.WithExplicitBucketBoundaries(bounds...))
	if err != nil {
		slog.Error("registering histogram failed; degrading to no-op", "name", name, "err", err)
		h, _ = metricnoop.NewMeterProvider().Meter(observabilityScope).Int64Histogram(name)
	}
	return h
}
