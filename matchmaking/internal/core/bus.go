package core

import (
	"context"
)

// MatchEvent is one match-related event delivered on a player's subscription:
// either a match result or the dissolution of the match the player was in.
// A dissolved event carries a zero Match; the player has been re-enqueued and
// the next match result arrives as a separate event.
type MatchEvent struct {
	Match     Match // The match carried by the event; zero when Dissolved
	Dissolved bool  // True when the event reports the match's dissolution
}

// MatchmakingBus defines the interface for interacting with the matchmaking
// queue and subscriptions. Queue-scoped operations (player queue, allocation
// queue, queue listing/removal) take the queue's id: subject scoping makes
// cross-queue consumption impossible by construction, so a dequeue reads only
// its own queue's stream. Per-player result delivery is queue-agnostic —
// player identity is queue-agnostic — so match publishing and subscription
// carry no queue scope.
type MatchmakingBus interface {
	// EnqueuePlayer adds a player to the given queue's matchmaking queue.
	EnqueuePlayer(ctx context.Context, queueID string, player Player) error
	// DequeuePlayer removes and returns the next available player from the
	// given queue's matchmaking queue.
	DequeuePlayer(ctx context.Context, queueID string) (Player, error)
	// PublishMatch publishes a match result to all players in the match.
	PublishMatch(ctx context.Context, match Match) error
	// PublishMatchDissolved signals the dissolution of a match to all players
	// in it: each player's subscription receives a dissolved event alongside
	// (instead of) a match-found delivery.
	PublishMatchDissolved(ctx context.Context, match Match) error
	// SubscribeMatch subscribes to a per-player subject and returns a channel
	// of match events: match results and dissolution signals.
	SubscribeMatch(ctx context.Context, playerID string) (<-chan MatchEvent, error)
	// EnqueueMatchAwaitingAllocation adds a completed match to the given
	// queue's allocation queue: matches awaiting a game server allocation,
	// delivered at least once to the allocator worker.
	EnqueueMatchAwaitingAllocation(ctx context.Context, queueID string, match Match) error
	// DequeueMatchAwaitingAllocation removes and returns the next match
	// awaiting allocation from the given queue's allocation queue.
	DequeueMatchAwaitingAllocation(ctx context.Context, queueID string) (Match, error)
	// RemovePlayer removes a specific player from the given queue's queue
	// (used for leaver cleanup on stream close or timeout).
	RemovePlayer(ctx context.Context, queueID string, playerID string) error
	// ListQueuedPlayers returns the players currently waiting on the given
	// queue's queue. Used by leaver timeout cleanup to find players that have
	// waited too long; it does not remove or consume them.
	ListQueuedPlayers(ctx context.Context, queueID string) ([]Player, error)
}
