package core

import (
	"context"
	"log/slog"
)

// PlayerStore interface defines the operations for a player store
type PlayerStore interface {
	Store(ctx context.Context, player Player) error
	NextCandidate(ctx context.Context) (Player, error)
	MatchWithParameters(ctx context.Context, player Player, parameters QueryParameters) (Match, error)
}

// Matchmaker implements the matchmaking logic using queue workers
type Matchmaker struct {
	store PlayerStore
}

// NewMatchmaker creates a new instance of Matchmaker.
func NewMatchmaker(store PlayerStore) *Matchmaker {
	return &Matchmaker{
		store: store,
	}
}

// RequestMatch makes the player available for maching, and then awaits for a match
func (m *Matchmaker) RequestMatch(ctx context.Context, playerID string) (<-chan []Player, error) {
	err := m.store.Store(ctx, Player{
		ID: playerID,
	})

	//TODO subscribe to a feedback channel or match queue

	return nil, err
}

type Match struct {
	Parties [][]Player
	Server  string //TODO prolly needs a server struct here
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
