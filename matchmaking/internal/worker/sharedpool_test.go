package worker

import (
	"sync"
	"testing"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func poolPlayers(ids ...string) []core.Player {
	out := make([]core.Player, 0, len(ids))
	for _, id := range ids {
		out = append(out, core.Player{ID: id})
	}
	return out
}

// TestSharedMatchPool_TryMergeSeatsAndPublish verifies the pool seats
// players into an unknown match (opening it), publishes exactly when the
// roster reaches matchSize, and rejects further seats on the full match with
// the capacity reason.
func TestSharedMatchPool_TryMergeSeatsAndPublish(t *testing.T) {
	pool := NewSharedMatchPool(3)

	// First seat: the match opens; not yet publishable.
	roster, publish, reason := pool.TryMerge("m1", poolPlayers("p1"))
	require.Empty(t, reason)
	assert.False(t, publish, "a partial match does not publish")
	assert.Len(t, roster, 1)

	// Second and third seats: the third fills the match.
	_, publish, reason = pool.TryMerge("m1", poolPlayers("p2"))
	require.Empty(t, reason)
	assert.False(t, publish)

	roster, publish, reason = pool.TryMerge("m1", poolPlayers("p3"))
	require.Empty(t, reason)
	assert.True(t, publish, "filling the match publishes it")
	assert.Len(t, roster, 3)

	// The full match rejects further seats: another instance claimed the
	// seat first, and the stale proposal's player returns to the queue.
	_, publish, reason = pool.TryMerge("m1", poolPlayers("p4"))
	assert.Equal(t, reasonCapacity, reason, "a full match must reject with capacity")
	assert.False(t, publish)
}

// TestSharedMatchPool_TryMergeDedupes verifies players already seated in a
// match are not double-counted, and a merge that adds no seat never
// republishes a full match.
func TestSharedMatchPool_TryMergeDedupes(t *testing.T) {
	pool := NewSharedMatchPool(2)

	_, publish, reason := pool.TryMerge("m1", poolPlayers("p1", "p2"))
	require.Empty(t, reason)
	require.True(t, publish)

	// Re-merging the same players adds no seat: accepted, not republished.
	roster, publish, reason := pool.TryMerge("m1", poolPlayers("p1", "p2"))
	require.Empty(t, reason)
	assert.Len(t, roster, 2, "existing seats are deduplicated")
	assert.False(t, publish, "a merge that adds no seat never republishes")
}

// TestSharedMatchPool_Snapshot verifies the pool view served to matchmaker
// instances: matches carry their seated players, and completed matches stay
// visible so stale proposals can see they are full. The version advances on
// every accepted merge.
func TestSharedMatchPool_Snapshot(t *testing.T) {
	pool := NewSharedMatchPool(2)

	first := pool.Snapshot()
	assert.Empty(t, first.GetMatches(), "an empty pool snapshots empty")

	_, _, reason := pool.TryMerge("m1", poolPlayers("p1"))
	require.Empty(t, reason)
	_, _, reason = pool.TryMerge("m2", poolPlayers("p2", "p3"))
	require.Empty(t, reason)

	snap := pool.Snapshot()
	require.Len(t, snap.GetMatches(), 2, "the full match stays visible for stale proposals")
	assert.Greater(t, snap.GetVersion(), first.GetVersion())

	byID := make(map[string]*externalv1.MatchInfo, len(snap.GetMatches()))
	for _, m := range snap.GetMatches() {
		byID[m.GetMatchId()] = m
	}
	require.Contains(t, byID, "m1")
	require.Len(t, byID["m1"].GetPlayers(), 1)
	assert.Equal(t, int32(1), byID["m1"].GetPartyCount())
	require.Contains(t, byID, "m2")
	assert.Equal(t, int32(2), byID["m2"].GetPartyCount())
}

// TestSharedMatchPool_ConcurrentSeatClaimsArbitrate verifies the atomicity
// contract fleets rely on: when instances race for the last seats of a match,
// the pool seats exactly matchSize players, publishes exactly once, and
// rejects the rest — the losers' players return to the matchmaking queue.
func TestSharedMatchPool_ConcurrentSeatClaimsArbitrate(t *testing.T) {
	pool := NewSharedMatchPool(2)

	const claimants = 8
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		published int
		rejected  int
	)
	start := make(chan struct{})

	for i := 0; i < claimants; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, publish, reason := pool.TryMerge("m1", poolPlayers(string(rune('a'+i))))
			mu.Lock()
			defer mu.Unlock()
			if publish {
				published++
			}
			if reason != "" {
				rejected++
			}
		}(i)
	}
	close(start)
	wg.Wait()

	assert.Equal(t, 1, published, "exactly one claimant fills the match and publishes")
	// Two claimants are seated (the second one publishes); the rest are
	// rejected — the seats were claimed first.
	assert.Equal(t, claimants-2, rejected, "the losers are rejected — the seats were claimed first")

	snap := pool.Snapshot()
	require.Len(t, snap.GetMatches(), 1)
	assert.Equal(t, int32(2), snap.GetMatches()[0].GetPartyCount(), "the pool holds exactly matchSize players")
}
