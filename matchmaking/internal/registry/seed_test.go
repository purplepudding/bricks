package registry

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSeedSnapshot verifies the deployment seed parses into the default
// queue configured to mirror today's behavior (designs D10/D11): matches
// complete at the old `match_size` on the queue's single team, and every
// other knob carries the code-constant defaults — retry caps 3/3, leaver
// 30s/5s, concurrency 1, no external endpoints. The tail of the test pins
// the defaults themselves to today's constants: the seed relies on them, so
// a default drift fails here loudly rather than silently changing what
// seeded deployments match at.
func TestSeedSnapshot(t *testing.T) {
	snapshot := SeedSnapshot()
	require.Contains(t, snapshot, SettingsKey, "the seed writes the queues key")

	reg, err := ParseRegistry(snapshot)
	require.NoError(t, err, "the seeded snapshot must parse")

	require.Equal(t, 1, reg.Len(), "the seed configures exactly one queue")
	queue, ok := reg.Get(DefaultQueueID)
	require.True(t, ok, "the seed configures the default queue")

	// Teams mirror the removed `match_size` config: one two-seat team, so a
	// match completes at today's size.
	require.Len(t, queue.Teams, 1)
	assert.Equal(t, defaultQueueTeamLabel, queue.Teams[0].Label)
	assert.Equal(t, int32(defaultQueueTeamSize), queue.Teams[0].Size)
	assert.Equal(t, int32(2), queue.MatchSize(), "matches complete at today's size")

	// Every omitted knob falls back to the defaults, which mirror today's
	// code constants (design D11).
	assert.Equal(t, DefaultPlayerRetryCap, queue.PlayerRetryCap)
	assert.Equal(t, DefaultAllocationRetryCap, queue.AllocationRetryCap)
	assert.Equal(t, DefaultLeaverTimeout, queue.LeaverTimeout)
	assert.Equal(t, DefaultLeaverPatchiness, queue.LeaverPatchiness)
	assert.Equal(t, DefaultConcurrency, queue.WorkerConcurrency)
	assert.Equal(t, DefaultConcurrency, queue.AllocatorConcurrency)

	// The seams are off, as today's empty external_addr/allocator_addr config.
	assert.Empty(t, queue.ExternalMatchmakingAddr)
	assert.Empty(t, queue.AllocatorAddr)

	// The defaults the seed relies on, pinned to today's constants.
	assert.Equal(t, int32(3), DefaultPlayerRetryCap)
	assert.Equal(t, int32(3), DefaultAllocationRetryCap)
	assert.Equal(t, 30*time.Second, DefaultLeaverTimeout)
	assert.Equal(t, 5*time.Second, DefaultLeaverPatchiness)
	assert.Equal(t, int32(1), DefaultConcurrency)
}
