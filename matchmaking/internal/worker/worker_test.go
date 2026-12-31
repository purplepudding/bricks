package worker

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBus is an in-memory MatchmakingBus used to drive the worker loop.
type fakeBus struct {
	players   chan core.Player
	published chan core.Match

	// allocations carries matches the worker enqueued for server allocation
	// instead of publishing them (allocation-enabled mode).
	allocations chan core.Match
	// dissolved carries matches whose dissolution was signaled.
	dissolved chan core.Match

	// requeued records players re-enqueued after a proposal rejection.
	mu       sync.Mutex
	requeued []core.Player
	// queuedPlayers is the snapshot ListQueuedPlayers returns.
	queuedPlayers []core.Player
	// removed records the players the leaver cleanup removed.
	removed []string
}

var _ core.MatchmakingBus = (*fakeBus)(nil)

func (f *fakeBus) EnqueuePlayer(ctx context.Context, _ string, player core.Player) error {
	f.mu.Lock()
	f.requeued = append(f.requeued, player)
	f.mu.Unlock()
	select {
	case f.players <- player:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeBus) DequeuePlayer(ctx context.Context, _ string) (core.Player, error) {
	select {
	case p := <-f.players:
		return p, nil
	case <-ctx.Done():
		return core.Player{}, ctx.Err()
	}
}

func (f *fakeBus) PublishMatch(ctx context.Context, match core.Match) error {
	select {
	case f.published <- match:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeBus) PublishMatchDissolved(ctx context.Context, match core.Match) error {
	select {
	case f.dissolved <- match:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeBus) SubscribeMatch(ctx context.Context, playerID string) (<-chan core.MatchEvent, error) {
	return nil, nil
}

func (f *fakeBus) EnqueueMatchAwaitingAllocation(ctx context.Context, _ string, match core.Match) error {
	select {
	case f.allocations <- match:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeBus) DequeueMatchAwaitingAllocation(ctx context.Context, _ string) (core.Match, error) {
	select {
	case m := <-f.allocations:
		return m, nil
	case <-ctx.Done():
		return core.Match{}, ctx.Err()
	}
}

func (f *fakeBus) RemovePlayer(ctx context.Context, _, playerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, playerID)
	return nil
}

func (f *fakeBus) ListQueuedPlayers(ctx context.Context, _ string) ([]core.Player, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queuedPlayers, nil
}

// RequeuedPlayers returns the players the bus received via EnqueuePlayer
// after the worker started.
func (f *fakeBus) RequeuedPlayers() []core.Player {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]core.Player, len(f.requeued))
	copy(out, f.requeued)
	return out
}

// RemovedPlayers returns the player ids the bus received via RemovePlayer
// (leaver cleanups).
func (f *fakeBus) RemovedPlayers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.removed))
	copy(out, f.removed)
	return out
}

// deciderFunc adapts a function to the MatchDecider interface.
type deciderFunc func(context.Context, core.Player, *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error)

func (f deciderFunc) Decide(ctx context.Context, player core.Player, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	return f(ctx, player, pool)
}

// TestWorker_ConsumeFindPlacePublish verifies the worker consumes a queued
// player, resolves a match through the decider seam, and publishes the
// resulting match.
func TestWorker_ConsumeFindPlacePublish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:   make(chan core.Player),
		published: make(chan core.Match, 1),
	}

	decideCalls := make(chan core.Player, 4)
	w := NewWorker(bus, deciderFunc(func(_ context.Context, player core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		decideCalls <- player
		return &externalv1.ProposedMatchUpdate{
			Placements: []*externalv1.PlayerPlacement{{PlayerId: player.ID}},
		}, nil
	}), WorkerConfig{MatchSize: 2, Concurrency: 1})

	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	// Enqueue a player; the send blocks until the worker dequeues it.
	bus.players <- core.Player{ID: "player-1", State: core.PlayerWaiting}

	select {
	case match := <-bus.published:
		require.Len(t, match.Players(), 1)
		assert.Equal(t, "player-1", match.Players()[0].ID)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for worker to publish a match")
	}

	select {
	case player := <-decideCalls:
		assert.Equal(t, "player-1", player.ID)
	case <-time.After(2 * time.Second):
		t.Fatal("decider was not called for the queued player")
	}

	// Cancelling the context must stop the worker loop.
	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not shut down after context cancellation")
	}
}

// TestWorker_FindMatchErrorIsSkipped verifies a decision failure does not
// crash the worker; the player is not matched, nothing is published, and the
// loop continues and shuts down cleanly on cancellation.
func TestWorker_FindMatchErrorIsSkipped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:   make(chan core.Player),
		published: make(chan core.Match, 1),
	}

	w := NewWorker(bus, deciderFunc(func(_ context.Context, _ core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		return nil, assert.AnError
	}), WorkerConfig{})

	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	// Enqueue a player the worker will dequeue but fail to match.
	bus.players <- core.Player{ID: "player-2", State: core.PlayerWaiting}

	// Give the worker a moment to process and fail, then shut it down.
	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not shut down after context cancellation")
	}

	select {
	case <-bus.published:
		t.Fatal("worker should not publish a match when the decision fails")
	default:
	}
}

// TestLocalStubDeciderSeatsPlayer verifies the local strategy preserves the
// worker's original behavior: every player is seated into a new match
// (empty match id) with a placement of its own.
func TestLocalStubDeciderSeatsPlayer(t *testing.T) {
	player := core.Player{ID: "p1", Address: "addr", Latency: 42, Region: "eu", CreatedAt: time.Now()}
	update, err := NewLocalStubDecider(nil).Decide(context.Background(), player, &externalv1.MatchPool{})
	require.NoError(t, err)
	require.Len(t, update.GetPlacements(), 1)
	assert.Equal(t, "p1", update.GetPlacements()[0].GetPlayerId())
	assert.Equal(t, "", update.GetPlacements()[0].GetTeamLabel(), "a queue without teams seats players unlabelled")
	assert.Equal(t, "", update.GetMatchId(), "empty match id asks the worker to create a new match")
}

// TestLocalStubDeciderTeamAssignment verifies the local strategy on a queue
// that configures teams: every player is seated into a new match
// immediately (the stub's documented contract), and each solo match carries
// a team label — players are seated round-robin across the queue's teams in
// configured order, so the proposal satisfies the worker's team guardrail.
func TestLocalStubDeciderTeamAssignment(t *testing.T) {
	teams := []registry.Team{{Label: "red", Size: 2}, {Label: "blue", Size: 2}}
	stub := NewLocalStubDecider(teams)

	// The first three players seat red, blue, red — round-robin in
	// configured order.
	for i, want := range []string{"red", "blue", "red"} {
		player := core.Player{ID: fmt.Sprintf("p%d", i+1)}
		update, err := stub.Decide(context.Background(), player, &externalv1.MatchPool{})
		require.NoError(t, err)
		require.Len(t, update.GetPlacements(), 1)
		assert.Equal(t, want, update.GetPlacements()[0].GetTeamLabel())
	}

	// Every seat is still immediate: the empty match id asks the worker to
	// create a new match, so solo matches publish without waiting for the
	// other teams to fill.
	update, err := stub.Decide(context.Background(), core.Player{ID: "p4"}, &externalv1.MatchPool{})
	require.NoError(t, err)
	assert.Equal(t, "", update.GetMatchId())
}

// TestNewDeciderEmptyAddressUsesLocalStrategy verifies an empty external
// address disables the seam: the local strategy is used and no external
// service is dialed.
func TestNewDeciderEmptyAddressUsesLocalStrategy(t *testing.T) {
	decider, err := NewDecider("", nil, "")
	require.NoError(t, err)
	_, ok := decider.(*LocalStubDecider)
	require.True(t, ok, "empty external address must select the local strategy")
}

// TestWorker_SharedPoolFullMatchRequeuesPlayer verifies the fleet rejection
// path end to end: with a common pool, a proposal that seats a player into a
// match another instance already filled is rejected by the pool's capacity
// arbitration (the guardrail's capacity check is delegated to the pool), and
// the player is returned to the matchmaking queue under the retry semantics —
// re-enqueued preserving CreatedAt until the cap, then dropped as timed out.
func TestWorker_SharedPoolFullMatchRequeuesPlayer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:   make(chan core.Player, 4),
		published: make(chan core.Match, 4),
	}

	// The common pool already holds a full match: every seat claim on it
	// is rejected — another instance claimed the seats first.
	pool := NewSharedMatchPool(2)
	_, _, reason := pool.TryMerge("m1", poolPlayers("x1", "x2"))
	require.Empty(t, reason)

	createdAt := time.Now().Add(-time.Minute)
	decider := deciderFunc(func(_ context.Context, player core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		return &externalv1.ProposedMatchUpdate{
			MatchId:    "m1",
			Placements: placements(player.ID),
		}, nil
	})

	w := NewWorker(bus, decider, WorkerConfig{MatchSize: 2, Concurrency: 1, MaxRetries: 1}, WithSharedPool(pool))
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	bus.players <- core.Player{ID: "p1", State: core.PlayerWaiting, CreatedAt: createdAt}

	// MaxRetries=1: one re-enqueue, then the player is dropped as timed out
	// (two capacity rejections total, no further re-enqueues).
	require.Eventually(t, func() bool {
		return w.RejectionsByReason()[reasonCapacity] == 2
	}, 2*time.Second, 10*time.Millisecond)

	requeued := bus.RequeuedPlayers()
	require.Len(t, requeued, 1, "the rejected player is re-enqueued exactly once")
	assert.Equal(t, "p1", requeued[0].ID)
	assert.Equal(t, createdAt, requeued[0].CreatedAt, "re-enqueue must preserve wait time")

	select {
	case match := <-bus.published:
		t.Fatalf("the player must not be published: %v", match)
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

// TestWorker_SharedPoolSeatRaceRequeuesLoser verifies the stale-view
// collision the common pool arbitrates: two workers pull different players
// from the same queue and both propose to fill the last seat of a match. The
// pool seats the first claimant (the match publishes) and rejects the other —
// the seat was claimed first — and the loser's player is returned to the
// matchmaking queue.
func TestWorker_SharedPoolSeatRaceRequeuesLoser(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:   make(chan core.Player, 4),
		published: make(chan core.Match, 4),
	}

	// A match with one open seat, seeded by a third party; both workers'
	// views show it as fillable.
	pool := NewSharedMatchPool(2)
	_, _, reason := pool.TryMerge("m1", poolPlayers("x1"))
	require.Empty(t, reason)

	// The sleep widens the race window: both decisions are in flight while
	// the match still shows one open seat in each worker's view.
	decider := deciderFunc(func(_ context.Context, player core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		time.Sleep(15 * time.Millisecond)
		return &externalv1.ProposedMatchUpdate{
			MatchId:    "m1",
			Placements: placements(player.ID),
		}, nil
	})

	w1 := NewWorker(bus, decider, WorkerConfig{MatchSize: 2, Concurrency: 1, MaxRetries: 1}, WithSharedPool(pool))
	w2 := NewWorker(bus, decider, WorkerConfig{MatchSize: 2, Concurrency: 1, MaxRetries: 1}, WithSharedPool(pool))
	done1, done2 := make(chan error, 1), make(chan error, 1)
	go func() { done1 <- w1.Run(ctx) }()
	go func() { done2 <- w2.Run(ctx) }()

	createdAt := time.Now().Add(-time.Minute)
	bus.players <- core.Player{ID: "p1", State: core.PlayerWaiting, CreatedAt: createdAt}
	bus.players <- core.Player{ID: "p2", State: core.PlayerWaiting, CreatedAt: createdAt}

	// The race resolves deterministically: one claimant fills the match and
	// publishes; the loser is rejected (capacity) and returned to the
	// matchmaking queue. The retry caps are per worker, so the loser can be
	// re-enqueued once per instance before it is dropped as timed out —
	// at-least-once delivery across the fleet.
	require.Eventually(t, func() bool {
		return len(bus.RequeuedPlayers()) >= 1
	}, 2*time.Second, 10*time.Millisecond)

	// Exactly one publish: the claimant's, with the seeded player plus the
	// winner — the loser is not seated.
	select {
	case match := <-bus.published:
		require.Len(t, match.Players(), 2)
		assert.Equal(t, "m1", match.MatchId)
	case <-time.After(2 * time.Second):
		t.Fatal("the winning claim was not published")
	}
	select {
	case extra := <-bus.published:
		t.Fatalf("exactly one match may publish from the race: %v", extra)
	default:
	}

	// The loser returned to the matchmaking queue, wait time preserved:
	// every re-enqueue is the losing player's (the winner was published).
	requeued := bus.RequeuedPlayers()
	require.NotEmpty(t, requeued, "the losing player is re-enqueued")
	for _, p := range requeued {
		assert.Contains(t, []string{"p1", "p2"}, p.ID)
		assert.Equal(t, createdAt, p.CreatedAt)
	}

	cancel()
	for _, done := range []chan error{done1, done2} {
		select {
		case err := <-done:
			assert.ErrorIs(t, err, context.Canceled)
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not shut down after context cancellation")
		}
	}
}

// TestWorker_AllocationEnabledEnqueuesCompletedMatch verifies the
// allocation-enabled accept path (design D5): a tracked match that reaches
// the configured size is enqueued onto the allocation queue instead of
// being published — it was already evicted from the fillable pool by
// mergeAndSeatLocked — and the result arrives only once the allocator
// worker has allocated a server and published.
func TestWorker_AllocationEnabledEnqueuesCompletedMatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:     make(chan core.Player, 4),
		published:   make(chan core.Match, 4),
		allocations: make(chan core.Match, 4),
	}

	// Both players seat into tracked match "m1"; whichever acceptance fills
	// it to the configured size completes the match.
	decider := deciderFunc(func(_ context.Context, player core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		return &externalv1.ProposedMatchUpdate{
			MatchId:    "m1",
			Placements: placements(player.ID),
		}, nil
	})

	w := NewWorker(bus, decider, WorkerConfig{MatchSize: 2, Concurrency: 1, AllocatorAddr: "allocator.internal:8080"})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	createdAt := time.Now()
	bus.players <- core.Player{ID: "p1", State: core.PlayerWaiting, CreatedAt: createdAt}
	bus.players <- core.Player{ID: "p2", State: core.PlayerWaiting, CreatedAt: createdAt}

	// The completed match is enqueued for allocation...
	select {
	case match := <-bus.allocations:
		assert.Equal(t, "m1", match.MatchId)
		require.Len(t, match.Players(), 2)
		assert.ElementsMatch(t, []string{"p1", "p2"}, []string{match.Players()[0].ID, match.Players()[1].ID})
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the completed match to be enqueued")
	}

	// ...and not published: the result arrives only after allocation.
	select {
	case match := <-bus.published:
		t.Fatalf("match must not be published while awaiting allocation: %v", match)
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

// TestWorker_DissolvedPlayerReEnqueuedIsRematched verifies players that come
// back to matchmaking after a dissolution (design D7): the allocator worker's
// dissolve re-enqueues seated players with a fresh wait budget, and the
// matchmaking worker must match them again — the membership guardrail must
// not reject them on the dissolved match's stale seated record.
func TestWorker_DissolvedPlayerReEnqueuedIsRematched(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:     make(chan core.Player, 8),
		published:   make(chan core.Match, 4),
		allocations: make(chan core.Match, 8),
	}

	// Both players seat into tracked match "m1"; whichever acceptance fills
	// it to the configured size completes the match.
	decider := deciderFunc(func(_ context.Context, player core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		return &externalv1.ProposedMatchUpdate{
			MatchId:    "m1",
			Placements: placements(player.ID),
		}, nil
	})

	w := NewWorker(bus, decider, WorkerConfig{MatchSize: 2, Concurrency: 1, AllocatorAddr: "allocator.internal:8080"})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	createdAt := time.Now()
	bus.players <- core.Player{ID: "p1", State: core.PlayerWaiting, CreatedAt: createdAt}
	bus.players <- core.Player{ID: "p2", State: core.PlayerWaiting, CreatedAt: createdAt}

	// The completed match is enqueued for allocation...
	select {
	case match := <-bus.allocations:
		assert.Equal(t, "m1", match.MatchId)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the completed match to be enqueued")
	}

	// ...then the match dissolves: both seated players come back on the
	// players queue with a fresh wait budget — exactly what the allocator
	// worker's dissolve does over the bus.
	fresh := createdAt.Add(time.Second)
	bus.players <- core.Player{ID: "p1", State: core.PlayerWaiting, CreatedAt: fresh}
	bus.players <- core.Player{ID: "p2", State: core.PlayerWaiting, CreatedAt: fresh}

	// The worker matches them again: the completed match is enqueued for
	// allocation a second time — not rejected by the membership guardrail on
	// the dissolved match's stale seated record.
	select {
	case match := <-bus.allocations:
		assert.Equal(t, "m1", match.MatchId)
		require.Len(t, match.Players(), 2)
	case <-time.After(2 * time.Second):
		t.Fatal("dissolved players were not re-matched after re-enqueue")
	}

	// No membership rejection fired against the re-enqueued players.
	assert.NotContains(t, w.RejectionsByReason(), reasonMembership)

	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not shut down after context cancellation")
	}
}

// TestWorker_AllocationDisabledPublishesCompletedMatch verifies the degraded
// mode (design D6): with no allocator address configured, the same
// completed-match scenario publishes directly — exactly the behavior before
// allocation existed — and nothing is enqueued for allocation.
func TestWorker_AllocationDisabledPublishesCompletedMatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:     make(chan core.Player, 4),
		published:   make(chan core.Match, 4),
		allocations: make(chan core.Match, 4),
	}

	decider := deciderFunc(func(_ context.Context, player core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		return &externalv1.ProposedMatchUpdate{
			MatchId:    "m1",
			Placements: placements(player.ID),
		}, nil
	})

	w := NewWorker(bus, decider, WorkerConfig{MatchSize: 2, Concurrency: 1})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	bus.players <- core.Player{ID: "p1", State: core.PlayerWaiting}
	bus.players <- core.Player{ID: "p2", State: core.PlayerWaiting}

	select {
	case match := <-bus.published:
		assert.Equal(t, "m1", match.MatchId)
		require.Len(t, match.Players(), 2)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the completed match to publish")
	}

	select {
	case match := <-bus.allocations:
		t.Fatalf("no match may be enqueued for allocation when allocation is disabled: %v", match)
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
