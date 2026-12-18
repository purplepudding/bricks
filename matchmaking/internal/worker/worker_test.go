package worker

import (
	"context"
	"testing"
	"time"

	matchmakingv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBus is an in-memory MatchmakingBus used to drive the worker loop.
type fakeBus struct {
	players   chan core.Player
	published chan core.Match
}

var _ core.MatchmakingBus = (*fakeBus)(nil)

func (f *fakeBus) EnqueuePlayer(ctx context.Context, player core.Player) error {
	f.players <- player
	return nil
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
	f.published <- match
	return nil
}

func (f *fakeBus) SubscribeMatch(ctx context.Context, playerID string) (<-chan core.Match, error) {
	return nil, nil
}

func (f *fakeBus) RemovePlayer(ctx context.Context, playerID string) error {
	return nil
}

func (f *fakeBus) ListQueuedPlayers(ctx context.Context) ([]core.Player, error) {
	return nil, nil
}

// TestWorker_ConsumeFindPlacePublish verifies the worker consumes a queued
// player, resolves a match, and publishes the resulting match.
func TestWorker_ConsumeFindPlacePublish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:   make(chan core.Player),
		published: make(chan core.Match, 1),
	}

	var findMatchCalls []string
	w := NewWorker(bus, func(ctx context.Context, playerID string) (*matchmakingv1.Match, error) {
		findMatchCalls = append(findMatchCalls, playerID)
		return &matchmakingv1.Match{}, nil
	}, WorkerConfig{QueueSize: 100, MatchSize: 2, Concurrency: 1})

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

	assert.Equal(t, []string{"player-1"}, findMatchCalls)

	// Cancelling the context must stop the worker loop.
	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not shut down after context cancellation")
	}
}

// TestWorker_FindMatchErrorIsSkipped verifies a match-resolution failure does
// not crash the worker; the loop continues and shuts down cleanly on cancellation.
func TestWorker_FindMatchErrorIsSkipped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:   make(chan core.Player),
		published: make(chan core.Match, 1),
	}

	w := NewWorker(bus, func(ctx context.Context, playerID string) (*matchmakingv1.Match, error) {
		return nil, assert.AnError
	}, WorkerConfig{})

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
		t.Fatal("worker should not publish a match when match resolution fails")
	default:
	}
}
