package worker

import (
	"context"
	"sync"
	"testing"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newGuardrailWorker builds a worker wired for direct guardrail validation
// tests; guardrail state is set up by the caller. The queue runs without a
// team configuration — the legacy match-size-only path.
func newGuardrailWorker(matchSize int32) *Worker {
	return NewWorker(&fakeBus{players: make(chan core.Player), published: make(chan core.Match)},
		NewLocalStubDecider(nil), WorkerConfig{MatchSize: matchSize, Concurrency: 1})
}

// newTeamGuardrailWorker builds a worker configured with the queue's teams
// for the team-guardrail tests (design D8): the guardrail validates every
// placement against them and the match size derives from the team
// composition.
func newTeamGuardrailWorker(teams []registry.Team) *Worker {
	return NewWorker(&fakeBus{players: make(chan core.Player), published: make(chan core.Match)},
		NewLocalStubDecider(teams), WorkerConfig{Teams: teams, Concurrency: 1})
}

func placements(ids ...string) []*externalv1.PlayerPlacement {
	out := make([]*externalv1.PlayerPlacement, 0, len(ids))
	for _, id := range ids {
		out = append(out, &externalv1.PlayerPlacement{PlayerId: id})
	}
	return out
}

// placementsOn builds placements for ids, all seated on the named team.
func placementsOn(label string, ids ...string) []*externalv1.PlayerPlacement {
	out := make([]*externalv1.PlayerPlacement, 0, len(ids))
	for _, id := range ids {
		out = append(out, &externalv1.PlayerPlacement{PlayerId: id, TeamLabel: label})
	}
	return out
}

// TestValidateProposal_Accept verifies a well-formed proposal (seats the
// subject, all referenced players waiting, within capacity, no collisions)
// passes the guardrail and merges into the open match.
func TestValidateProposal_Accept(t *testing.T) {
	// MatchSize 3: the open match already holds p0, and the delta seats p1+p2,
	// so the merged match is exactly at capacity.
	w := newGuardrailWorker(3)
	subject := core.Player{ID: "p1"}

	w.inFlight[subject.ID] = subject
	w.queue = []core.Player{{ID: "p2"}}
	w.openMatches["m1"] = []core.TeamSeats{{Players: []core.Player{{ID: "p0"}}}}

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placements("p1", "p2"),
	}

	assert.Equal(t, "", w.validateProposalLocked(subject, update), "valid proposal must be accepted")

	match, publish, mergeReason := w.mergeAndSeatLocked(subject, update)
	assert.Empty(t, mergeReason, "the shared-pool-less merge must be accepted")
	assert.True(t, publish, "the acceptance fills the match to match_size, so it publishes")
	assert.Equal(t, "m1", match.MatchId)
	require.Len(t, match.Players(), 3, "merge keeps existing seated players plus the delta")
	ids := make([]string, 0, len(match.Players()))
	for _, p := range match.Players() {
		ids = append(ids, p.ID)
	}
	assert.ElementsMatch(t, []string{"p0", "p1", "p2"}, ids)
	assert.Contains(t, w.seated, "p1")
	assert.Contains(t, w.seated, "p2")
}

// TestValidateProposal_NewUntrackedMatch verifies an empty match id seats the
// proposal's players as a new match without registering it in the open-match
// registry (the local stub's publish behavior).
func TestValidateProposal_NewUntrackedMatch(t *testing.T) {
	w := newGuardrailWorker(1)
	subject := core.Player{ID: "p1"}
	w.inFlight[subject.ID] = subject

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "",
		Placements: placements("p1"),
	}

	assert.Equal(t, "", w.validateProposalLocked(subject, update))
	match, publish, mergeReason := w.mergeAndSeatLocked(subject, update)
	assert.Empty(t, mergeReason)
	assert.True(t, publish, "an untracked match is a complete decision, published immediately")
	assert.Equal(t, "", match.MatchId)
	assert.Empty(t, w.openMatches, "new untracked matches are not registered")
	assert.Contains(t, w.seated, "p1")
}

// TestValidateProposal_NotSeated verifies a proposal that does not seat the
// player it was made for is rejected (the player would otherwise be lost).
func TestValidateProposal_NotSeated(t *testing.T) {
	w := newGuardrailWorker(2)
	subject := core.Player{ID: "p1"}
	w.inFlight[subject.ID] = subject
	w.queue = []core.Player{{ID: "p2"}}

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placements("p2"),
	}

	assert.Equal(t, reasonNotSeated, w.validateProposalLocked(subject, update))
}

// TestValidateProposal_Membership verifies a proposal referencing a player
// that is no longer waiting (absent from the queue snapshot, not seated, not
// in flight) is rejected.
func TestValidateProposal_Membership(t *testing.T) {
	w := newGuardrailWorker(2)
	subject := core.Player{ID: "p1"}
	w.inFlight[subject.ID] = subject
	// "ghost" is not in the queue snapshot and not seated.

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placements("p1", "ghost"),
	}

	assert.Equal(t, reasonMembership, w.validateProposalLocked(subject, update))
}

// TestValidateProposal_MembershipSeatedPlayer verifies a proposal referencing
// a player already seated by an accepted proposal is rejected.
func TestValidateProposal_MembershipSeatedPlayer(t *testing.T) {
	w := newGuardrailWorker(2)
	subject := core.Player{ID: "p1"}
	w.inFlight[subject.ID] = subject
	w.seated["p2"] = struct{}{}

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placements("p1", "p2"),
	}

	assert.Equal(t, reasonMembership, w.validateProposalLocked(subject, update))
}

// TestValidateProposal_Capacity verifies a proposal that would seat more
// players than match_size is rejected.
func TestValidateProposal_Capacity(t *testing.T) {
	w := newGuardrailWorker(2)
	subject := core.Player{ID: "p1"}
	w.inFlight[subject.ID] = subject
	w.queue = []core.Player{{ID: "p2"}, {ID: "p3"}}

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placements("p1", "p2", "p3"),
	}

	assert.Equal(t, reasonCapacity, w.validateProposalLocked(subject, update))
}

// TestValidateProposal_Collision verifies a proposal referencing another
// player whose decision is still in flight is rejected: concurrent decisions
// both see a pool without each other's pending match, and this check prevents
// double-use.
func TestValidateProposal_Collision(t *testing.T) {
	w := newGuardrailWorker(3)
	subject := core.Player{ID: "p1"}
	other := core.Player{ID: "p2"}
	w.inFlight[subject.ID] = subject
	w.inFlight[other.ID] = other

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placements("p1", "p2"),
	}

	assert.Equal(t, reasonCollision, w.validateProposalLocked(subject, update))
}

// TestValidateProposal_TeamLabelUnconfigured verifies a placement naming a
// team the queue does not configure is rejected: the queue's teams are the
// only teams a placement may name (design D8).
func TestValidateProposal_TeamLabelUnconfigured(t *testing.T) {
	w := newTeamGuardrailWorker([]registry.Team{{Label: "red", Size: 2}, {Label: "blue", Size: 2}})
	subject := core.Player{ID: "p1"}
	w.inFlight[subject.ID] = subject
	w.queue = []core.Player{{ID: "p2"}}

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: append(placements("p1"), &externalv1.PlayerPlacement{PlayerId: "p2", TeamLabel: "green"}),
	}

	assert.Equal(t, reasonTeamLabel, w.validateProposalLocked(subject, update))
}

// TestValidateProposal_TeamLabelEmpty verifies an empty team label is
// rejected on a team queue: a queue's teams are validated with non-empty
// labels, so a placement without one names no team (the strict reading of
// the external contract — no auto-assign).
func TestValidateProposal_TeamLabelEmpty(t *testing.T) {
	w := newTeamGuardrailWorker([]registry.Team{{Label: "red", Size: 2}})
	subject := core.Player{ID: "p1"}
	w.inFlight[subject.ID] = subject
	w.queue = []core.Player{{ID: "p2"}}

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placements("p1", "p2"), // no labels: unconfigured
	}

	assert.Equal(t, reasonTeamLabel, w.validateProposalLocked(subject, update))
}

// TestValidateProposal_TeamCapacity verifies a proposal seating a team beyond
// its configured size is rejected, even while the match-wide roster stays
// within the match size: the merged open match's seats plus the delta
// placements must not exceed any team's size.
func TestValidateProposal_TeamCapacity(t *testing.T) {
	w := newTeamGuardrailWorker([]registry.Team{{Label: "red", Size: 2}, {Label: "blue", Size: 2}})
	subject := core.Player{ID: "p3"}
	w.inFlight[subject.ID] = subject
	w.queue = []core.Player{{ID: "p4"}}
	// The open match already holds two players on red: the match-wide
	// capacity (4) is not exceeded, but red is full.
	w.openMatches["m1"] = []core.TeamSeats{
		{Label: "red", Players: []core.Player{{ID: "p1"}, {ID: "p2"}}},
	}

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: append(placementsOn("blue", "p3"), &externalv1.PlayerPlacement{PlayerId: "p4", TeamLabel: "red"}),
	}

	assert.Equal(t, reasonTeamCapacity, w.validateProposalLocked(subject, update))
}

// TestValidateProposal_CapacityWithTeams verifies the match-wide capacity
// check uses the sum of the queue's team sizes: a proposal seating more
// players than the teams can hold is rejected as capacity.
func TestValidateProposal_CapacityWithTeams(t *testing.T) {
	w := newTeamGuardrailWorker([]registry.Team{{Label: "red", Size: 2}})
	subject := core.Player{ID: "p1"}
	w.inFlight[subject.ID] = subject
	w.queue = []core.Player{{ID: "p2"}, {ID: "p3"}}

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placementsOn("red", "p1", "p2", "p3"),
	}

	assert.Equal(t, reasonCapacity, w.validateProposalLocked(subject, update))
}

// TestMerge_AllTeamsFullPublishes verifies the publish semantics for team
// queues: a tracked match publishes only when every configured team is full,
// so partial matches stay in the open pool for the external service to fill,
// and the acceptance that fills the last team publishes the full roster —
// every player receives exactly one match result.
func TestMerge_AllTeamsFullPublishes(t *testing.T) {
	w := newTeamGuardrailWorker([]registry.Team{{Label: "red", Size: 2}, {Label: "blue", Size: 1}})

	// p1 seats on red: red half-full, blue empty — the match stays open.
	p1 := core.Player{ID: "p1"}
	w.inFlight[p1.ID] = p1
	w.queue = []core.Player{{ID: "p2"}, {ID: "p3"}}
	match, publish, mergeReason := w.mergeAndSeatLocked(p1, &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placementsOn("red", "p1"),
	})
	assert.Empty(t, mergeReason)
	assert.False(t, publish, "red is half-full and blue empty: the match stays open")
	require.Len(t, match.Teams, 1)
	assert.Equal(t, "red", match.Teams[0].Label)
	require.Len(t, match.Teams[0].Players, 1)
	assert.Equal(t, "red", match.Teams[0].Players[0].TeamLabel, "the seated player carries its team")
	assert.Contains(t, w.openMatches, "m1", "the open match stays in the pool for filling")

	// p2 fills red: blue is still empty — the match stays open.
	p2 := w.queue[0]
	w.inFlight[p2.ID] = p2
	match2, publish2, mergeReason2 := w.mergeAndSeatLocked(p2, &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placementsOn("red", "p2"),
	})
	assert.Empty(t, mergeReason2)
	assert.False(t, publish2, "red full but blue empty: the match stays open")
	require.Len(t, match2.Teams, 1)
	assert.Len(t, match2.Teams[0].Players, 2)

	// p3 fills blue: every team is full — this acceptance publishes.
	p3 := w.queue[1]
	w.inFlight[p3.ID] = p3
	match3, publish3, mergeReason3 := w.mergeAndSeatLocked(p3, &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placementsOn("blue", "p3"),
	})
	assert.Empty(t, mergeReason3)
	assert.True(t, publish3, "filling the last team publishes the match")
	require.Len(t, match3.Teams, 2)
	assert.Equal(t, "red", match3.Teams[0].Label)
	assert.Equal(t, "blue", match3.Teams[1].Label)
	assert.Len(t, match3.Teams[0].Players, 2)
	assert.Len(t, match3.Teams[1].Players, 1)
	assert.NotContains(t, w.openMatches, "m1", "the completed match is evicted from the pool")
	assert.Contains(t, w.seated, "p1")
	assert.Contains(t, w.seated, "p2")
	assert.Contains(t, w.seated, "p3")
}

// TestMerge_PartialFillStaysOpen verifies the publish semantics for tracked
// matches: a match that has not reached match_size stays in the open pool
// (not published), and the acceptance that fills it publishes the full
// roster — so every player receives exactly one match result.
func TestMerge_PartialFillStaysOpen(t *testing.T) {
	w := newGuardrailWorker(2)
	subject := core.Player{ID: "p1"}
	w.inFlight[subject.ID] = subject
	w.queue = []core.Player{{ID: "p2"}}

	update := &externalv1.ProposedMatchUpdate{MatchId: "m1", Placements: placements("p1")}
	match, publish, mergeReason := w.mergeAndSeatLocked(subject, update)
	assert.Empty(t, mergeReason)
	assert.False(t, publish, "a half-filled match stays in the open pool")
	assert.Len(t, match.Players(), 1)
	assert.Contains(t, w.openMatches, "m1", "the open match stays in the pool for filling")

	// The next player fills the match: this acceptance publishes it.
	p2 := w.queue[0]
	w.inFlight[p2.ID] = p2
	update2 := &externalv1.ProposedMatchUpdate{MatchId: "m1", Placements: placements("p2")}
	match2, publish2, mergeReason2 := w.mergeAndSeatLocked(p2, update2)
	assert.Empty(t, mergeReason2)
	assert.True(t, publish2, "filling the match publishes it")
	require.Len(t, match2.Players(), 2)
}

// TestWorker_RejectionReenqueuesPreservingWaitTime verifies a rejected
// proposal re-enqueues the player preserving CreatedAt, and the player is
// eventually matched when the next proposal is valid.
func TestWorker_RejectionReenqueuesPreservingWaitTime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:   make(chan core.Player, 2),
		published: make(chan core.Match, 2),
	}
	createdAt := time.Now().Add(-time.Minute)

	var mu sync.Mutex
	calls := 0
	decider := deciderFunc(func(_ context.Context, player core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			// First proposal references a player that is no longer waiting.
			return &externalv1.ProposedMatchUpdate{
				MatchId:    "m1",
				Placements: placements(player.ID, "ghost"),
			}, nil
		}
		return &externalv1.ProposedMatchUpdate{
			Placements: placements(player.ID),
		}, nil
	})

	w := NewWorker(bus, decider, WorkerConfig{MatchSize: 2, Concurrency: 1})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	bus.players <- core.Player{ID: "p1", State: core.PlayerWaiting, CreatedAt: createdAt}

	// First proposal is rejected (player re-enqueued); the second is accepted.
	select {
	case match := <-bus.published:
		assert.Len(t, match.Players(), 1)
		assert.Equal(t, "p1", match.Players()[0].ID)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not publish after re-enqueue")
	}

	requeued := bus.RequeuedPlayers()
	require.Len(t, requeued, 1)
	assert.Equal(t, "p1", requeued[0].ID)
	assert.Equal(t, createdAt, requeued[0].CreatedAt, "re-enqueue must preserve wait time")

	assert.Equal(t, int64(1), w.RejectionsByReason()[reasonMembership])

	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not shut down after context cancellation")
	}
}

// TestWorker_RetryCapDropsPlayer verifies a player whose proposals keep being
// rejected is re-enqueued up to MaxRetries, then dropped as timed out without
// further re-enqueues or publishes.
func TestWorker_RetryCapDropsPlayer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:   make(chan core.Player, 4),
		published: make(chan core.Match, 4),
	}

	// Every proposal references a ghost player: all are rejected.
	decider := deciderFunc(func(_ context.Context, player core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		return &externalv1.ProposedMatchUpdate{
			MatchId:    "m1",
			Placements: placements(player.ID, "ghost"),
		}, nil
	})

	w := NewWorker(bus, decider, WorkerConfig{MatchSize: 2, Concurrency: 1, MaxRetries: 1})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	bus.players <- core.Player{ID: "p1", State: core.PlayerWaiting}

	// MaxRetries=1: one re-enqueue, then the player is dropped as timed out
	// (two rejections total, no further re-enqueues).
	require.Eventually(t, func() bool {
		return w.RejectionsByReason()[reasonMembership] == 2
	}, 2*time.Second, 10*time.Millisecond)

	assert.Len(t, bus.RequeuedPlayers(), 1, "dropped player must not be re-enqueued again")

	select {
	case <-bus.published:
		t.Fatal("dropped player must not be published")
	default:
	}

	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not shut down after context cancellation")
	}
}
