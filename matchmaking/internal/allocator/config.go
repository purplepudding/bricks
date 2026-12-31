package allocator

import (
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
)

// AllocatorWorkerConfigFromQueue builds the allocator worker configuration
// for a queue from its registry configuration (design D11): the queue's
// allocation retry cap and allocator concurrency become the loop's knobs,
// and the queue id scopes the loop to the queue's allocation subject
// (design D7). Editing a queue's configuration in settings applies to its
// allocator loop without a redeploy.
//
// The supervisor constructs one allocator worker per registry queue through
// this builder. The registry is the source of truth for deployed loops:
// knobs a queue leaves unset already carry the registry's parse-time
// defaults, so no further fallback is applied here.
func AllocatorWorkerConfigFromQueue(queue registry.Queue) AllocatorWorkerConfig {
	return AllocatorWorkerConfig{
		QueueID:     queue.QueueID,
		Concurrency: queue.AllocatorConcurrency,
		RetryCap:    queue.AllocationRetryCap,
	}
}
