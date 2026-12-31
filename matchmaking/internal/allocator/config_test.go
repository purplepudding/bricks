package allocator

import (
	"testing"

	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestAllocatorWorkerConfigFromQueue verifies the allocator worker
// configuration is built from the queue's registry configuration (design
// D11): the queue's allocation retry cap and allocator concurrency become
// the loop's knobs, and the queue id scopes the loop to the queue's
// allocation subject (design D7).
func TestAllocatorWorkerConfigFromQueue(t *testing.T) {
	queue := registry.Queue{
		QueueID:              "arena",
		AllocatorConcurrency: 4,
		AllocationRetryCap:   7,
	}

	cfg := AllocatorWorkerConfigFromQueue(queue)

	assert.Equal(t, "arena", cfg.QueueID, "the loop serves the queue's allocation queue")
	assert.Equal(t, int32(4), cfg.Concurrency, "the queue's allocator concurrency")
	assert.Equal(t, int32(7), cfg.RetryCap, "the queue's allocation retry cap")
}

// TestAllocatorWorkerConfigFromQueueDefaults verifies a queue whose knobs
// are left unset carries the registry's parse-time defaults into the
// allocator worker config: the loop applies exactly the queue's
// configuration, no more and no less.
func TestAllocatorWorkerConfigFromQueueDefaults(t *testing.T) {
	value, err := structpb.NewValue([]any{
		map[string]any{
			registry.FieldQueueID: "arena",
			registry.FieldTeams: []any{
				map[string]any{registry.FieldTeamLabel: "solo", registry.FieldTeamSize: float64(2)},
			},
		},
	})
	require.NoError(t, err)

	parsed, err := registry.ParseRegistry(map[string]*structpb.Value{
		registry.SettingsKey: value,
	})
	require.NoError(t, err)

	cfg := AllocatorWorkerConfigFromQueue(parsed.Queues()[0])

	assert.Equal(t, "arena", cfg.QueueID)
	assert.Equal(t, int32(registry.DefaultAllocationRetryCap), cfg.RetryCap,
		"an unset retry cap carries the registry's default")
	assert.Equal(t, int32(registry.DefaultConcurrency), cfg.Concurrency,
		"an unset concurrency carries the registry's default")
}
