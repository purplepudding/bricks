package external

import (
	"testing"

	"github.com/google/uuid"
	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPoolMatchmaker_SeatsPlayersIntoExpectedMatches verifies the core seats
// players into the expected matches at match_size: compact fill fills the
// fullest match with room, and a new match is opened when none has room.
func TestPoolMatchmaker_SeatsPlayersIntoExpectedMatches(t *testing.T) {
	core := NewPoolMatchmaker(2)

	p1 := &externalv1.PlayerInfo{Id: "p1"}
	p2 := &externalv1.PlayerInfo{Id: "p2"}
	p3 := &externalv1.PlayerInfo{Id: "p3"}
	p4 := &externalv1.PlayerInfo{Id: "p4"}

	// Each decision sees an empty pool; the core's registry tracks its own
	// proposals until Bricks confirms them through a snapshot.
	u1, err := core.Decide(p1, &externalv1.MatchPool{})
	require.NoError(t, err)
	assert.NotEmpty(t, u1.GetMatchId(), "first player opens a new match")
	require.Len(t, u1.GetPlacements(), 1)
	assert.Equal(t, "p1", u1.GetPlacements()[0].GetPlayerId())

	u2, err := core.Decide(p2, &externalv1.MatchPool{})
	require.NoError(t, err)
	assert.Equal(t, u1.GetMatchId(), u2.GetMatchId(), "second player fills the open match")

	// The open match is now full (match_size 2): the next player opens a new
	// match.
	u3, err := core.Decide(p3, &externalv1.MatchPool{})
	require.NoError(t, err)
	assert.NotEqual(t, u1.GetMatchId(), u3.GetMatchId(), "full match must not be reused")

	u4, err := core.Decide(p4, &externalv1.MatchPool{})
	require.NoError(t, err)
	assert.Equal(t, u3.GetMatchId(), u4.GetMatchId(), "fourth player fills the second match")
}

// TestPoolMatchmaker_FillsMatchesFromPoolSnapshot verifies matches Bricks
// holds in the pool snapshot become fill candidates even when the core has
// not proposed them, and the core respects match_size across sources.
func TestPoolMatchmaker_FillsMatchesFromPoolSnapshot(t *testing.T) {
	core := NewPoolMatchmaker(2)

	// Bricks holds two open matches: one full, one with a single seat.
	pool := &externalv1.MatchPool{
		Version: 7,
		Matches: []*externalv1.MatchInfo{
			{
				MatchId:    "bricks-full",
				PartyCount: 2,
				Players: []*externalv1.PlayerInfo{
					{Id: "x1"}, {Id: "x2"},
				},
			},
			{
				MatchId:    "bricks-open",
				PartyCount: 1,
				Players:    []*externalv1.PlayerInfo{{Id: "x3"}},
			},
		},
	}

	u, err := core.Decide(&externalv1.PlayerInfo{Id: "p1"}, pool)
	require.NoError(t, err)
	assert.Equal(t, "bricks-open", u.GetMatchId(), "the match with room must be filled")

	// That match is now full; the next player opens a new match (the full
	// snapshot match stays unfilled).
	u2, err := core.Decide(&externalv1.PlayerInfo{Id: "p2"}, pool)
	require.NoError(t, err)
	assert.NotEqual(t, "bricks-open", u2.GetMatchId())
	assert.NotEqual(t, "bricks-full", u2.GetMatchId())
}

// TestPoolMatchmaker_NewMatchPerPlayerWhenSizeOne verifies match_size 1
// seats every player into its own match.
func TestPoolMatchmaker_NewMatchPerPlayerWhenSizeOne(t *testing.T) {
	core := NewPoolMatchmaker(1)

	u1, err := core.Decide(&externalv1.PlayerInfo{Id: "p1"}, &externalv1.MatchPool{})
	require.NoError(t, err)
	u2, err := core.Decide(&externalv1.PlayerInfo{Id: "p2"}, &externalv1.MatchPool{})
	require.NoError(t, err)
	assert.NotEqual(t, u1.GetMatchId(), u2.GetMatchId())
}

// TestPoolMatchmaker_PlaceholderTeamLabel verifies placements carry an empty
// team label until the core knows the queue's teams: the reference core does
// not invent labels (team-aware placement arrives with per-team pool
// occupancy).
func TestPoolMatchmaker_PlaceholderTeamLabel(t *testing.T) {
	core := NewPoolMatchmaker(2)
	u, err := core.Decide(&externalv1.PlayerInfo{Id: "p1"}, &externalv1.MatchPool{})
	require.NoError(t, err)
	require.Len(t, u.GetPlacements(), 1)
	assert.Equal(t, "", u.GetPlacements()[0].GetTeamLabel())
}

// TestPoolMatchmaker_MatchIDsAreUUIDs verifies matches the core opens are
// identified by uuids: identifiers never collide across fleet instances, so
// every instance can reference any match in the common pool.
func TestPoolMatchmaker_MatchIDsAreUUIDs(t *testing.T) {
	core := NewPoolMatchmaker(2)

	u1, err := core.Decide(&externalv1.PlayerInfo{Id: "p1"}, &externalv1.MatchPool{})
	require.NoError(t, err)
	_, err = uuid.Parse(u1.GetMatchId())
	require.NoError(t, err, "opened match id must be a uuid")

	// A second core opens ids from the same namespace: distinct, never
	// colliding.
	other := NewPoolMatchmaker(2)
	u2, err := other.Decide(&externalv1.PlayerInfo{Id: "p2"}, &externalv1.MatchPool{})
	require.NoError(t, err)
	_, err = uuid.Parse(u2.GetMatchId())
	require.NoError(t, err)
	assert.NotEqual(t, u1.GetMatchId(), u2.GetMatchId())
}

// TestPoolMatchmaker_ConvergesWithCommonPool verifies the fleet convergence
// rule: when the common pool holds more players in a match the core already
// knows — seatings by other matchmaker instances the core has not seen — the
// pool's roster wins. The core stops proposing to fill a match that is
// already full instead of stranding players behind a capacity-rejected
// proposal.
func TestPoolMatchmaker_ConvergesWithCommonPool(t *testing.T) {
	core := NewPoolMatchmaker(3)

	// The core opens a match and seats one player.
	u1, err := core.Decide(&externalv1.PlayerInfo{Id: "p1"}, &externalv1.MatchPool{})
	require.NoError(t, err)
	matchID := u1.GetMatchId()

	// The common pool has since been filled to match_size by other
	// instances (seatings the core has not seen).
	pool := &externalv1.MatchPool{
		Version: 5,
		Matches: []*externalv1.MatchInfo{
			{
				MatchId:    matchID,
				PartyCount: 3,
				Players: []*externalv1.PlayerInfo{
					{Id: "p1"}, {Id: "q1"}, {Id: "q2"},
				},
			},
		},
	}

	// The match is full in the pool: the core adopts the pool's roster and
	// opens a new match instead of proposing to fill the full one.
	u2, err := core.Decide(&externalv1.PlayerInfo{Id: "p2"}, pool)
	require.NoError(t, err)
	assert.NotEqual(t, matchID, u2.GetMatchId(), "a full match must not be proposed to fill")

	// The adopted match stays full for further decisions too.
	u3, err := core.Decide(&externalv1.PlayerInfo{Id: "p3"}, pool)
	require.NoError(t, err)
	assert.NotEqual(t, matchID, u3.GetMatchId())
}
