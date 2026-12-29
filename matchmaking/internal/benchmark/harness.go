package benchmark

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/worker"
)

// Config is the benchmark load profile. Per the design (D7) the profile is a
// fixed player count at a fixed arrival rate with match_size 2; the defaults
// are tuned during the spike.
type Config struct {
	// Players is the total number of players submitted.
	Players int
	// Arrival is the interval between player arrivals.
	Arrival time.Duration
	// MatchSize is the party size the worker's guardrail enforces.
	MatchSize int32
	// Concurrency is the number of in-flight decisions the dispatcher allows.
	Concurrency int32
	// BatchSize and MaxWait are the worker-side batch controls for the B
	// pattern (ignored by the other adapters).
	BatchSize int
	MaxWait   time.Duration
	// RunTimeout caps the whole run; players still waiting when it expires
	// are reported as unmatched.
	RunTimeout time.Duration
}

// Result is the per-pattern metric set collected from one benchmark run.
type Result struct {
	Pattern string
	// Players is the total number submitted; Matched is how many received a
	// published match; MatchRate is Matched/Players.
	Players   int
	Matched   int
	MatchRate float64
	// MatchedPerSec is matched players divided by wall time.
	MatchedPerSec float64
	WallTime      time.Duration
	// LatencyP50/P95/P99 are enqueue→MatchFound latencies of the matched
	// players (wait time is preserved across re-enqueues, so a rejected
	// player's latency includes its retries).
	LatencyP50 time.Duration
	LatencyP95 time.Duration
	LatencyP99 time.Duration
	// LatencyMin/Mean/Max report the per-player time-to-match distribution —
	// the fastest match, the average wait, and the slowest (a tail player
	// re-enqueued after a guardrail rejection) — alongside the aggregate
	// percentiles.
	LatencyMin  time.Duration
	LatencyMean time.Duration
	LatencyMax  time.Duration
	// RequestsPerPlayer and BytesPerPlayer average the gRPC traffic the
	// decider adapter generated (unary calls and stream messages; proto-
	// encoded payload sizes).
	RequestsPerPlayer float64
	BytesPerPlayer    float64
	// Rejections are the guardrail rejection counts by reason; RejectionRate
	// is total rejections divided by players.
	Rejections    map[string]int64
	RejectionRate float64
	// PoolLagAvg and PoolLagMax report the A1 version lag at decision time
	// (worker pool version minus last version pushed to the service); zero
	// for patterns that carry the pool with every request or session.
	PoolLagAvg float64
	PoolLagMax uint64
}

// Run drives the real worker (concurrent dispatcher + guardrail) with the
// given decider over the fixed load profile and collects the per-pattern
// metric set. The load generator enqueues Players at the configured arrival
// interval; the run ends when every player has been matched or RunTimeout
// expires. The worker is shut down cleanly either way.
func Run(ctx context.Context, cfg Config, decider worker.MatchDecider, stats StatsSource) (*Result, error) {
	runCtx, cancel := context.WithTimeout(ctx, cfg.RunTimeout)
	defer cancel()

	tracker := &latencyTracker{}
	bus := newHarnessBus(tracker.record)

	w := worker.NewWorker(bus, decider, worker.WorkerConfig{
		QueueSize:   int32(cfg.Players),
		MatchSize:   cfg.MatchSize,
		Concurrency: cfg.Concurrency,
	})

	done := make(chan error, 1)
	go func() { done <- w.Run(runCtx) }()

	// Load generator: a fixed player count at a fixed arrival interval.
	start := time.Now()
	if err := generateLoad(runCtx, bus, cfg); err != nil {
		return nil, err
	}

	// Wait for every player to be matched, the worker to exit, or the run
	// timeout to expire.
	awaitCompletion(runCtx, done, tracker, cfg.Players)

	wall := time.Since(start)
	cancel() // stop the worker; Run returns context.Canceled
	<-done

	result := buildResult(cfg.Players, tracker.count(), wall, w.RejectionsByReason(),
		stats.Requests(), stats.Bytes(), tracker.sorted())
	if lagStats, ok := stats.(PoolLagStats); ok {
		result.PoolLagAvg, result.PoolLagMax = lagStats.VersionLag()
	}
	return result, nil
}

// latencyTracker accumulates the enqueue→MatchFound latencies of matched
// players and the matched count. The harness bus records every published
// match through it; the benchmark reads the totals once the run is over.
type latencyTracker struct {
	mu        sync.Mutex
	latencies []time.Duration
	matched   int
}

// record accounts for one published match: every seated player's time from
// enqueue to MatchFound (wait time is preserved across re-enqueues, so a
// rejected player's latency includes its retries).
func (t *latencyTracker) record(match core.Match) {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, party := range match.Parties {
		for _, p := range party {
			t.latencies = append(t.latencies, now.Sub(p.CreatedAt))
			t.matched++
		}
	}
}

// count returns the number of matched players so far.
func (t *latencyTracker) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.matched
}

// sorted returns a copy of the recorded latencies in ascending order.
func (t *latencyTracker) sorted() []time.Duration {
	t.mu.Lock()
	ls := make([]time.Duration, len(t.latencies))
	copy(ls, t.latencies)
	t.mu.Unlock()
	sort.Slice(ls, func(i, j int) bool { return ls[i] < ls[j] })
	return ls
}

// generateLoad enqueues cfg.Players players at the configured arrival
// interval; it returns once the load is in or the run context expires (the
// wait loop then reports the unmatched remainder).
func generateLoad(ctx context.Context, bus core.MatchmakingBus, cfg Config) error {
	for i := 0; i < cfg.Players; i++ {
		player := core.Player{
			ID:        fmt.Sprintf("player-%d", i),
			Address:   "10.0.0.1:0",
			Latency:   20,
			Region:    "test",
			State:     core.PlayerWaiting,
			CreatedAt: time.Now(),
		}
		if err := bus.EnqueuePlayer(ctx, player); err != nil {
			return fmt.Errorf("enqueue %s: %w", player.ID, err)
		}
		if i < cfg.Players-1 {
			select {
			case <-time.After(cfg.Arrival):
			case <-ctx.Done():
				return nil
			}
		}
	}
	return nil
}

// awaitCompletion waits until every player has been matched, the worker(s)
// have exited, or the run deadline expires.
func awaitCompletion(ctx context.Context, done <-chan error, tracker *latencyTracker, total int) {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		// Stop waiting when everyone matched or the run deadline expired;
		// without the deadline check a fired runCtx makes the select below
		// permanently ready and this loop spins.
		if tracker.count() >= total || ctx.Err() != nil {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
		case <-done:
		}
	}
}

// buildResult assembles the per-pattern metric set from the collected run
// totals: match and rejection rates, traffic per player, throughput, and
// the latency distribution (per-player min/mean/max alongside the p50/p95/p99
// percentiles). latencies must be sorted ascending.
func buildResult(players, matched int, wall time.Duration, rejections map[string]int64, requests, bytes int64, latencies []time.Duration) *Result {
	totalRejections := int64(0)
	for _, n := range rejections {
		totalRejections += n
	}

	result := &Result{
		Players:    players,
		Matched:    matched,
		WallTime:   wall,
		Rejections: rejections,
	}
	if players > 0 {
		result.MatchRate = float64(matched) / float64(players)
		result.RejectionRate = float64(totalRejections) / float64(players)
		result.RequestsPerPlayer = float64(requests) / float64(players)
		result.BytesPerPlayer = float64(bytes) / float64(players)
	}
	if wall > 0 {
		result.MatchedPerSec = float64(matched) / wall.Seconds()
	}
	if len(latencies) > 0 {
		result.LatencyMin = latencies[0]
		result.LatencyMax = latencies[len(latencies)-1]
		var sum time.Duration
		for _, d := range latencies {
			sum += d
		}
		result.LatencyMean = sum / time.Duration(len(latencies))
		result.LatencyP50 = percentile(latencies, 50)
		result.LatencyP95 = percentile(latencies, 95)
		result.LatencyP99 = percentile(latencies, 99)
	}
	return result
}

// percentile returns the p-th percentile (0-100) of a sorted duration slice.
func percentile(ds []time.Duration, p int) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	idx := (len(ds) * p) / 100
	if idx >= len(ds) {
		idx = len(ds) - 1
	}
	return ds[idx]
}
