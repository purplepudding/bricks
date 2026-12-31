package worker

import (
	"context"
	"fmt"
	"testing"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWorker_ConcurrentDecisionsAndCleanShutdown verifies the dispatcher keeps
// multiple decisions in flight (bounded by Concurrency) and shuts down
// cleanly on context cancellation. The decider blocks until released, so all
// decisions are provably in flight at the same time before any is accepted.
func TestWorker_ConcurrentDecisionsAndCleanShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const concurrency = 4
	const playerCount = 4

	bus := &fakeBus{
		players:   make(chan core.Player, playerCount),
		published: make(chan core.Match, playerCount),
	}

	entered := make(chan struct{}, playerCount)
	release := make(chan struct{})

	w := NewWorker(bus, deciderFunc(func(ctx context.Context, player core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		// Record entry into a decision; block until released so every
		// decision is in flight simultaneously.
		entered <- struct{}{}
		select {
		case <-release:
			return &externalv1.ProposedMatchUpdate{
				Placements: []*externalv1.PlayerPlacement{{PlayerId: player.ID}},
			}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}), WorkerConfig{MatchSize: playerCount, Concurrency: concurrency})

	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	for i := 0; i < playerCount; i++ {
		bus.players <- core.Player{ID: fmt.Sprintf("player-%d", i+1), State: core.PlayerWaiting}
	}

	// Every decision must enter the decider before any completes: the
	// dispatcher holds multiple decisions in flight concurrently.
	for i := 0; i < playerCount; i++ {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("decisions did not run concurrently")
		}
	}

	// Release the blocked decisions; each acceptance publishes a match.
	close(release)
	for i := 0; i < playerCount; i++ {
		select {
		case match := <-bus.published:
			require.Len(t, match.Players(), 1)
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not publish all matches")
		}
	}

	// Cancelling the context must stop the worker cleanly.
	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not shut down after context cancellation")
	}
}
