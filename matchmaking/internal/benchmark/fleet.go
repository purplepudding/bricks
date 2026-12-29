package benchmark

import (
	"context"
	"time"

	"github.com/purplepudding/bricks/matchmaking/internal/worker"
)

// FleetInstance bundles one matchmaker instance's decider adapter and its
// wire-traffic counters for a fleet run. Each instance is an independent
// matchmaker: its own decision core (and possibly-stale pool view), its own
// guardrail state, and its own connection to the reference service. The fleet
// is the core design every wire pattern runs under (D9): instances differ
// only in the interface they use to reach the external service — the decider
// adapter each one holds.
type FleetInstance struct {
	Decider worker.MatchDecider
	Stats   StatsSource
}

// RunFleet is the core driver of the benchmark: every wire pattern (A1, A2,
// B, C) runs under it. It drives a fleet of independent matchmaker instances
// over one shared player queue and one common match pool: every instance
// pulls from the same queue and proposes matches independently, and the
// common pool arbitrates seat claims atomically. When instances race for the
// last seat of a match, the pool seats the first proposal and rejects the
// other — the seat was claimed first — and the rejected player is returned to
// the matchmaking queue under the worker's existing retry semantics
// (re-enqueue preserving CreatedAt, per-worker cap, then dropped as timed
// out; the per-worker caps mean a player can retry more across instances).
// Completed matches stay in the pool so stale views can see they are full
// instead of opening stray one-player matches.
//
// The metric set is the per-pattern one (Result); wire traffic and guardrail
// rejections are summed across instances, and adapters that report pool
// version lag (A1) are aggregated across the fleet. The load profile is
// shared: one queue, one arrival generator.
//
// A finite run can end with stranded players — seated in incomplete matches
// that never publish because concurrent decisions on stale pool views
// scattered them across partial matches. The run waits for completion or
// quiescence (empty queue, nothing in flight), and the stranded tail is
// reported in Result.Stranded rather than burning the full run timeout.
func RunFleet(ctx context.Context, cfg Config, instances []FleetInstance) (*Result, error) {
	runCtx, cancel := context.WithTimeout(ctx, cfg.RunTimeout)
	defer cancel()

	pool := worker.NewSharedMatchPool(int(cfg.MatchSize))
	tracker := &latencyTracker{}
	bus := newHarnessBus(tracker.record)

	done := make(chan error, len(instances))
	var workers []*worker.Worker
	for _, inst := range instances {
		w := worker.NewWorker(bus, inst.Decider, worker.WorkerConfig{
			QueueSize:   int32(cfg.Players),
			MatchSize:   cfg.MatchSize,
			Concurrency: cfg.Concurrency,
			MaxRetries:  cfg.MaxRetries,
		}, worker.WithSharedPool(pool))
		workers = append(workers, w)
		go func() { done <- w.Run(runCtx) }()
	}

	// One load generator feeds the shared queue every instance pulls from.
	start := time.Now()
	if err := generateLoad(runCtx, bus, cfg); err != nil {
		cancel()
		return nil, err
	}

	// Wait for completion or quiescence: once the shared queue is empty and
	// no decision is in flight, no further match can be produced — the
	// remaining players are seated in incomplete matches (stranded) or were
	// dropped at the retry cap.
	quiescent := func() bool {
		queued, err := bus.ListQueuedPlayers(runCtx)
		if err != nil || len(queued) > 0 {
			return false
		}
		for _, w := range workers {
			if w.InFlightCount() > 0 {
				return false
			}
		}
		return true
	}
	awaitCompletion(runCtx, done, tracker, cfg.Players, quiescent)

	wall := time.Since(start)
	cancel() // stop the instances; Run returns context.Canceled
	for range instances {
		<-done
	}

	// Stranded players: seated in incomplete matches that never published.
	// The common pool is the fleet's source of truth for open matches (one
	// pool shared by every instance), so it is counted once. Snapshot after
	// the instances have exited, when no decision can still seat or unseat
	// a player.
	stranded := pool.OpenSeats()

	rejections := make(map[string]int64)
	for _, w := range workers {
		for reason, n := range w.RejectionsByReason() {
			rejections[reason] += n
		}
	}
	var requests, bytes int64
	for _, inst := range instances {
		requests += inst.Stats.Requests()
		bytes += inst.Stats.Bytes()
	}

	// Adapters that decide against an asynchronously synced pool view (A1)
	// report the version lag at decision time; aggregate across instances
	// (unweighted mean of the per-instance means, worst instance's max).
	var lagAvg float64
	var lagMax uint64
	var lagCount int
	for _, inst := range instances {
		if ls, ok := inst.Stats.(PoolLagStats); ok {
			avg, max := ls.VersionLag()
			lagAvg += avg
			if max > lagMax {
				lagMax = max
			}
			lagCount++
		}
	}

	result := buildResult(cfg.Players, tracker.count(), stranded, wall, rejections, requests, bytes, tracker.sorted())
	if lagCount > 0 {
		result.PoolLagAvg = lagAvg / float64(lagCount)
		result.PoolLagMax = lagMax
	}
	return result, nil
}
