package worker

import (
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
)

// WorkerConfigFromQueue builds the worker configuration for a queue from its
// registry configuration (design D11): the queue's player retry cap, leaver
// timeout/patchiness, worker concurrency, and team configuration become the
// worker's knobs, so editing a queue's configuration in settings applies to
// its worker without a redeploy. Match size is not a knob — it derives from
// the team composition (design D8), and the team configuration itself is
// carried so the worker's guardrail validates placements against the
// queue's teams — and the queue's allocator address gates the allocation
// branch (design D6).
//
// The supervisor constructs one worker per registry queue through this
// builder. The registry is the source of truth for deployed workers: knobs
// a queue leaves unset already carry the registry's parse-time defaults, so
// no further fallback is applied here.
func WorkerConfigFromQueue(queue registry.Queue) WorkerConfig {
	return WorkerConfig{
		QueueID:          queue.QueueID,
		MatchSize:        queue.MatchSize(),
		Teams:            queue.Teams,
		Concurrency:      queue.WorkerConcurrency,
		MaxRetries:       queue.PlayerRetryCap,
		LeaverTimeout:    queue.LeaverTimeout,
		LeaverPatchiness: queue.LeaverPatchiness,
		AllocatorAddr:    queue.AllocatorAddr,
	}
}
