package core

import (
	"context"
	"fmt"
)

// ValkeyBus is a stub implementation of MatchmakingBus for benchmarking purposes.
type ValkeyBus struct{}

// NewValkeyBus creates a new ValkeyBus instance.
func NewValkeyBus() *ValkeyBus {
	return &ValkeyBus{}
}

// EnqueuePlayer is a no-op stub.
func (b *ValkeyBus) EnqueuePlayer(ctx context.Context, queueID string, player Player) error {
	_ = queueID
	return nil
}

// DequeuePlayer returns an error as it's not implemented in the stub.
func (b *ValkeyBus) DequeuePlayer(ctx context.Context, queueID string) (Player, error) {
	_ = queueID
	return Player{}, fmt.Errorf("not implemented: ValkeyBus.DequeuePlayer")
}

// PublishMatch is a no-op stub.
func (b *ValkeyBus) PublishMatch(ctx context.Context, match Match) error {
	return nil
}

// PublishMatchDissolved is a no-op stub.
func (b *ValkeyBus) PublishMatchDissolved(ctx context.Context, match Match) error {
	return nil
}

// SubscribeMatch returns an empty channel as it's not implemented in the stub.
func (b *ValkeyBus) SubscribeMatch(ctx context.Context, playerID string) (<-chan MatchEvent, error) {
	return make(chan MatchEvent), nil
}

// EnqueueMatchAwaitingAllocation is a no-op stub.
func (b *ValkeyBus) EnqueueMatchAwaitingAllocation(ctx context.Context, queueID string, match Match) error {
	_ = queueID
	return nil
}

// DequeueMatchAwaitingAllocation returns an error as it's not implemented in the stub.
func (b *ValkeyBus) DequeueMatchAwaitingAllocation(ctx context.Context, queueID string) (Match, error) {
	_ = queueID
	return Match{}, fmt.Errorf("not implemented: ValkeyBus.DequeueMatchAwaitingAllocation")
}

// RemovePlayer is a no-op stub for the Valkey bus placeholder.
func (b *ValkeyBus) RemovePlayer(ctx context.Context, queueID string, playerID string) error {
	_ = ctx
	_ = queueID
	return nil
}

// ListQueuedPlayers is a stub: the Valkey bus placeholder has no queue yet, so it
// reports an empty queue.
func (b *ValkeyBus) ListQueuedPlayers(ctx context.Context, queueID string) ([]Player, error) {
	_ = ctx
	_ = queueID
	return []Player{}, nil
}
