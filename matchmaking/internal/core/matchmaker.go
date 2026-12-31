package core

import (
	"context"
	"log/slog"
	"time"
)

// PlayerStore interface defines the operations for a player store. Players are
// not persisted on enrollment — the matchmaking queue holds their record — so
// this store only serves match composition.
type PlayerStore interface {
	NextCandidate(ctx context.Context) (Player, error)
	MatchWithParameters(ctx context.Context, player Player, parameters QueryParameters) (Match, error)
}

// Matchmaker implements the matchmaking logic using queue workers
type Matchmaker struct {
	store PlayerStore
	bus   MatchmakingBus
}

// NewMatchmaker creates a new instance of Matchmaker.
func NewMatchmaker(store PlayerStore, bus MatchmakingBus) *Matchmaker {
	return &Matchmaker{
		store: store,
		bus:   bus,
	}
}

// RequestMatch makes the player available for matchmaking by enqueueing them onto
// the given queue's matchmaking queue. The queue record (identity, queue id,
// state waiting, enqueue time) and the opaque enrollment blob are the player's
// persisted state; no separate store write is needed. The blob rides the
// record untouched through dissolution re-enqueues and is handed to the
// queue's external matchmaking and allocation services (design D9).
func (m *Matchmaker) RequestMatch(ctx context.Context, queueID string, playerID string, externalData []byte) (<-chan []Player, error) {
	player := Player{
		ID:           playerID,
		QueueID:      queueID,
		State:        PlayerWaiting,
		CreatedAt:    time.Now(),
		ExternalData: externalData,
	}

	err := m.bus.EnqueuePlayer(ctx, queueID, player)
	if err != nil {
		return nil, err
	}

	return nil, nil
}

// Server identifies a game server a match is placed on. It is intentionally a
// struct so additional fields (region, capacity, ...) can be added later
// without breaking callers.
type Server struct {
	Name    string
	Address string // Network address the match connects to, host:port; empty when unassigned
}

type Match struct {
	MatchId string // Unique identifier for this match
	Parties [][]Player
	Server  Server // Server the match is placed on; zero value when unassigned
	//TODO do we want params back?
}

func (m *Matchmaker) MakeMatch(ctx context.Context) (*Match, error) {
	player, err := m.store.NextCandidate(ctx)
	if err != nil {
		return nil, err
	}
	slog.Info("Player found", "player", player)

	parameters, err := m.calculateQueryParameters(ctx, player)
	if err != nil {
		return nil, err
	}

	match, err := m.store.MatchWithParameters(ctx, player, parameters)
	if err != nil {
		return nil, err
	}

	return &match, nil
}

type QueryParameters struct {
	PlayerCount int64
}

func (m *Matchmaker) calculateQueryParameters(ctx context.Context, player Player) (QueryParameters, error) {
	return QueryParameters{}, nil
}
