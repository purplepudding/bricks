package core

import (
	"context"
)

// MatchmakingBus defines the interface for interacting with the matchmaking queue and subscriptions.
type MatchmakingBus interface {
	// EnqueuePlayer adds a player to the matchmaking queue.
	EnqueuePlayer(ctx context.Context, player Player) error
	// DequeuePlayer removes and returns the next available player from the matchmaking queue.
	DequeuePlayer(ctx context.Context) (Player, error)
	// PublishMatch publishes a match result to all players in the match.
	PublishMatch(ctx context.Context, match Match) error
	// SubscribeMatch subscribes to a per-player subject and returns a channel of matches.
	SubscribeMatch(ctx context.Context, playerID string) (<-chan Match, error)
	// RemovePlayer removes a specific player from the queue (used for leaver cleanup on stream close or timeout).
	RemovePlayer(ctx context.Context, playerID string) error
	// ListQueuedPlayers returns the players currently waiting on the queue. Used by
	// leaver timeout cleanup to find players that have waited too long; it does not
	// remove or consume them.
	ListQueuedPlayers(ctx context.Context) ([]Player, error)
}
