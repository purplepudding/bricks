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

	var (
		latMu     sync.Mutex
		latencies []time.Duration
		matched   int
	)
	bus := newHarnessBus(func(match core.Match) {
		now := time.Now()
		latMu.Lock()
		defer latMu.Unlock()
		for _, party := range match.Parties {
			for _, p := range party {
				latencies = append(latencies, now.Sub(p.CreatedAt))
				matched++
			}
		}
	})

	w := worker.NewWorker(bus, decider, worker.WorkerConfig{
		QueueSize:   int32(cfg.Players),
		MatchSize:   cfg.MatchSize,
		Concurrency: cfg.Concurrency,
	})

	done := make(chan error, 1)
	go func() { done <- w.Run(runCtx) }()

	// Load generator: a fixed player count at a fixed arrival interval.
	start := time.Now()
	for i := 0; i < cfg.Players; i++ {
		player := core.Player{
			ID:        fmt.Sprintf("player-%d", i),
			Address:   "10.0.0.1:0",
			Latency:   20,
			Region:    "test",
			State:     core.PlayerWaiting,
			CreatedAt: time.Now(),
		}
		if err := bus.EnqueuePlayer(runCtx, player); err != nil {
			return nil, fmt.Errorf("enqueue %s: %w", player.ID, err)
		}
		if i < cfg.Players-1 {
			select {
			case <-time.After(cfg.Arrival):
			case <-runCtx.Done():
				break
			}
		}
	}

	// Wait for every player to be matched, the worker to exit, or the run
	// timeout to expire.
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		latMu.Lock()
		full := matched >= cfg.Players
		latMu.Unlock()
		// Stop waiting when everyone matched or the run deadline expired;
		// without the deadline check a fired runCtx makes the select below
		// permanently ready and this loop spins.
		if full || runCtx.Err() != nil {
			break
		}
		select {
		case <-ticker.C:
		case <-runCtx.Done():
		case <-done:
		}
	}

	wall := time.Since(start)
	cancel() // stop the worker; Run returns context.Canceled
	<-done

	rejections := w.RejectionsByReason()
	latMu.Lock()
	ls := make([]time.Duration, len(latencies))
	copy(ls, latencies)
	latMu.Unlock()
	sort.Slice(ls, func(i, j int) bool { return ls[i] < ls[j] })

	totalRejections := int64(0)
	for _, n := range rejections {
		totalRejections += n
	}

	result := &Result{
		Players:    cfg.Players,
		Matched:    matched,
		WallTime:   wall,
		Rejections: rejections,
	}
	if cfg.Players > 0 {
		result.MatchRate = float64(matched) / float64(cfg.Players)
		result.RejectionRate = float64(totalRejections) / float64(cfg.Players)
		result.RequestsPerPlayer = float64(stats.Requests()) / float64(cfg.Players)
		result.BytesPerPlayer = float64(stats.Bytes()) / float64(cfg.Players)
	}
	if wall > 0 {
		result.MatchedPerSec = float64(matched) / wall.Seconds()
	}
	if len(ls) > 0 {
		result.LatencyP50 = percentile(ls, 50)
		result.LatencyP95 = percentile(ls, 95)
		result.LatencyP99 = percentile(ls, 99)
	}
	if lagStats, ok := stats.(PoolLagStats); ok {
		result.PoolLagAvg, result.PoolLagMax = lagStats.VersionLag()
	}
	return result, nil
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
