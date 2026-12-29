package benchmark

import (
	"context"
	"time"

	"github.com/purplepudding/bricks/matchmaking/internal/worker"
)

// FleetInstance bundles one matchmaker instance's decider adapter and its
// wire-traffic counters for a fleet run. Each instance is an independent
// matchmaker: its own decision core (and possibly-stale pool view), its own
// guardrail state, and its own connection to the reference service.
type FleetInstance struct {
	Decider worker.MatchDecider
	Stats   StatsSource
}

// RunFleet drives a fleet of independent matchmaker instances over one
// shared player queue and one common match pool: every instance pulls from
// the same queue and proposes matches independently, and the common pool
// arbitrates seat claims atomically. When instances race for the last seat
// of a match, the pool seats the first proposal and rejects the other —
// the seat was claimed first — and the rejected player is returned to the
// matchmaking queue under the worker's existing retry semantics (re-enqueue
// preserving CreatedAt, per-worker cap, then dropped as timed out; the
// per-worker caps mean a player can retry more across instances). Completed
// matches stay in the pool so stale views can see they are full instead of
// opening stray one-player matches.
//
// The metric set is the per-pattern one from Run; wire traffic and guardrail
// rejections are summed across instances. The load profile is shared: one
// queue, one arrival generator.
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

	awaitCompletion(runCtx, done, tracker, cfg.Players)

	wall := time.Since(start)
	cancel() // stop the instances; Run returns context.Canceled
	for range instances {
		<-done
	}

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

	return buildResult(cfg.Players, tracker.count(), wall, rejections, requests, bytes, tracker.sorted()), nil
}
