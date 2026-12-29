package benchmark

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/purplepudding/bricks/matchmaking/internal/core"
)

// Config is the benchmark load profile. The core design (D9) is a fleet:
// every pattern runs under N independent matchmaker instances sharing one
// player queue and one common match pool; the profile is a fixed player
// count at a fixed arrival rate, tuned during the spike.
type Config struct {
	// Players is the total number of players submitted.
	Players int
	// Arrival is the interval between player arrivals.
	Arrival time.Duration
	// MatchSize is the party size the worker's guardrail enforces.
	MatchSize int32
	// Concurrency is the number of in-flight decisions each matchmaker
	// instance's dispatcher allows.
	Concurrency int32
	// MaxRetries caps how often a player may be re-enqueued after a
	// rejection; zero selects the worker's default (3). Benchmark runs use
	// the default — cap exhaustion is a measured signal (players dropped as
	// timed out); tests asserting full seating raise the headroom so
	// fleet race churn cannot truncate the happy path.
	MaxRetries int32
	// BatchSize and MaxWait are the worker-side batch controls for the B
	// pattern (ignored by the other adapters).
	BatchSize int
	MaxWait   time.Duration
	// RunTimeout caps the whole run; players still waiting when it expires
	// are reported as unmatched. A run also ends early when the fleet goes
	// quiescent (empty queue, no in-flight decisions): the remaining players
	// are terminal — seated in incomplete matches or dropped at the retry
	// cap — and waiting longer cannot match them.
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
	// Stranded is how many players were still seated in incomplete matches
	// when the run ended: they took a seat, but their match never filled and
	// so never published. Finite fleet runs end this way — concurrent
	// decisions on stale pool views scatter players across partial matches,
	// and compact fill completes only some of them. Stranded players are not
	// lost, requeued, or rejected; they are the tail cost of stale-view
	// scatter. (Matched + Stranded + dropped + still-waiting = Players.)
	Stranded int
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

// awaitCompletion waits until every player has been matched, the fleet goes
// quiescent, or the run deadline expires. Quiescence (empty shared queue and
// no in-flight decisions) means no further match can be produced: the
// remaining players are seated in incomplete matches (stranded) or were
// dropped at the retry cap — waiting longer cannot match them. The quiescent
// observation must hold on two consecutive ticks to rule out a
// dequeue/claim race between observations.
func awaitCompletion(ctx context.Context, done <-chan error, tracker *latencyTracker, total int, quiescent func() bool) {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	streak := 0
	for {
		// Stop waiting when everyone matched or the run deadline expired;
		// without the deadline check a fired runCtx makes the select below
		// permanently ready and this loop spins.
		if tracker.count() >= total || ctx.Err() != nil {
			return
		}
		if quiescent() {
			streak++
			if streak >= 2 {
				return
			}
		} else {
			streak = 0
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
		case <-done:
		}
	}
}

// buildResult assembles the per-pattern metric set from the collected run
// totals: match, stranded, and rejection counts, traffic per player,
// throughput, and the latency distribution (per-player min/mean/max
// alongside the p50/p95/p99 percentiles). latencies must be sorted ascending.
func buildResult(players, matched, stranded int, wall time.Duration, rejections map[string]int64, requests, bytes int64, latencies []time.Duration) *Result {
	totalRejections := int64(0)
	for _, n := range rejections {
		totalRejections += n
	}

	result := &Result{
		Players:    players,
		Matched:    matched,
		Stranded:   stranded,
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
