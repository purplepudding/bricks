package worker

import (
	"context"
	"sync"
	"testing"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newGuardrailWorker builds a worker wired for direct guardrail validation
// tests; guardrail state is set up by the caller.
func newGuardrailWorker(matchSize int32) *Worker {
	return NewWorker(&fakeBus{players: make(chan core.Player), published: make(chan core.Match)},
		LocalStubDecider{}, WorkerConfig{MatchSize: matchSize, Concurrency: 1})
}

func placements(ids ...string) []*externalv1.PlayerPlacement {
	out := make([]*externalv1.PlayerPlacement, 0, len(ids))
	for _, id := range ids {
		out = append(out, &externalv1.PlayerPlacement{PlayerId: id})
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
	w.openMatches["m1"] = []core.Player{{ID: "p0"}}

	update := &externalv1.ProposedMatchUpdate{
		MatchId:    "m1",
		Placements: placements("p1", "p2"),
	}

	assert.Equal(t, "", w.validateProposalLocked(subject, update), "valid proposal must be accepted")

	match, publish, mergeReason := w.mergeAndSeatLocked(subject, update)
	assert.Empty(t, mergeReason, "the shared-pool-less merge must be accepted")
	assert.True(t, publish, "the acceptance fills the match to match_size, so it publishes")
	assert.Equal(t, "m1", match.MatchId)
	require.Len(t, match.Parties[0], 3, "merge keeps existing seated players plus the delta")
	ids := make([]string, 0, len(match.Parties[0]))
	for _, p := range match.Parties[0] {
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
	assert.Len(t, match.Parties[0], 1)
	assert.Contains(t, w.openMatches, "m1", "the open match stays in the pool for filling")

	// The next player fills the match: this acceptance publishes it.
	p2 := w.queue[0]
	w.inFlight[p2.ID] = p2
	update2 := &externalv1.ProposedMatchUpdate{MatchId: "m1", Placements: placements("p2")}
	match2, publish2, mergeReason2 := w.mergeAndSeatLocked(p2, update2)
	assert.Empty(t, mergeReason2)
	assert.True(t, publish2, "filling the match publishes it")
	require.Len(t, match2.Parties[0], 2)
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
		require.Len(t, match.Parties, 1)
		assert.Equal(t, "p1", match.Parties[0][0].ID)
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
