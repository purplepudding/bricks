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

// fakeBus is an in-memory MatchmakingBus used to drive the worker loop.
type fakeBus struct {
	players   chan core.Player
	published chan core.Match

	// requeued records players re-enqueued after a proposal rejection.
	mu       sync.Mutex
	requeued []core.Player
	// queuedPlayers is the snapshot ListQueuedPlayers returns.
	queuedPlayers []core.Player
}

var _ core.MatchmakingBus = (*fakeBus)(nil)

func (f *fakeBus) EnqueuePlayer(ctx context.Context, player core.Player) error {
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

func (f *fakeBus) DequeuePlayer(ctx context.Context) (core.Player, error) {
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

func (f *fakeBus) SubscribeMatch(ctx context.Context, playerID string) (<-chan core.Match, error) {
	return nil, nil
}

func (f *fakeBus) RemovePlayer(ctx context.Context, playerID string) error {
	return nil
}

func (f *fakeBus) ListQueuedPlayers(ctx context.Context) ([]core.Player, error) {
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
	}), WorkerConfig{QueueSize: 100, MatchSize: 2, Concurrency: 1})

	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	// Enqueue a player; the send blocks until the worker dequeues it.
	bus.players <- core.Player{ID: "player-1", State: core.PlayerWaiting}

	select {
	case match := <-bus.published:
		require.Len(t, match.Parties, 1)
		require.Len(t, match.Parties[0], 1)
		assert.Equal(t, "player-1", match.Parties[0][0].ID)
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
	update, err := (LocalStubDecider{}).Decide(context.Background(), player, &externalv1.MatchPool{})
	require.NoError(t, err)
	require.Len(t, update.GetPlacements(), 1)
	assert.Equal(t, "p1", update.GetPlacements()[0].GetPlayerId())
	assert.Equal(t, "", update.GetMatchId(), "empty match id asks the worker to create a new match")
}

// TestNewDeciderEmptyAddressUsesLocalStrategy verifies an empty external
// address disables the seam: the local strategy is used and no external
// service is dialed.
func TestNewDeciderEmptyAddressUsesLocalStrategy(t *testing.T) {
	decider, err := NewDecider("")
	require.NoError(t, err)
	_, ok := decider.(LocalStubDecider)
	require.True(t, ok, "empty external address must select the local strategy")
}
