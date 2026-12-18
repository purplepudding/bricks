package worker

import (
	"context"
	"fmt"
	"time"

	matchmakingv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
)

// WorkerConfig holds the configuration for the matchmaking worker.
type WorkerConfig struct {
	QueueSize        int32
	MatchSize        int32
	Concurrency      int32
	NATSURL          string
	LeaverTimeout    time.Duration
	LeaverPatchiness time.Duration
}

// Worker implements the matchmaking worker loop: dequeue → match → place → publish.
type Worker struct {
	bus       core.MatchmakingBus
	findMatch func(ctx context.Context, playerID string) (*matchmakingv1.Match, error)
	cfg       WorkerConfig
}

// NewWorker creates a new Worker instance. The findMatch strategy hook resolves
// the match (and optional server) for a player; a nil Match with a nil error
// means "create a new match".
func NewWorker(bus core.MatchmakingBus, findMatch func(ctx context.Context, playerID string) (*matchmakingv1.Match, error), cfg WorkerConfig) *Worker {
	return &Worker{
		bus:       bus,
		findMatch: findMatch,
		cfg:       cfg,
	}
}

// Run starts the worker loop. It continuously dequeues players, finds matches,
// places them, and publishes results.
func (w *Worker) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		player, err := w.bus.DequeuePlayer(ctx)
		if err != nil {
			// Check if it's a context cancellation
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
				// Temporary error, continue trying
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}

		// Find a match for this player
		hint, err := w.findMatch(ctx, player.ID)
		if err != nil {
			fmt.Printf("error finding match for player %s: %v\n", player.ID, err)
			continue
		}

		// Carry the resolved server (if any) into the match being placed.
		var server core.Server
		if hint.GetServer() != nil {
			server = core.Server{Name: hint.GetServer().GetName()}
		}

		// Place the player into a match
		var match core.Match
		if hint.GetMatchId() != "" {
			// Existing match - transition player to matched and add to that match
			match = core.Match{
				MatchId: hint.GetMatchId(),
				Parties: [][]core.Player{[]core.Player{player}},
				Server:  server,
			}
		} else {
			// Create a new match of configured size
			match = core.Match{
				Parties: [][]core.Player{[]core.Player{player}},
				Server:  server,
			}
		}

		// Publish the match result
		err = w.bus.PublishMatch(ctx, match)
		if err != nil {
			fmt.Printf("error publishing match for player %s: %v\n", player.ID, err)
		}
	}
}
