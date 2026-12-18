package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	queueStreamName  = "matchmaking-players"
	queueSubject     = "matchmaking.players"
	matchStreamName  = "matchmaking-matches"
	matchSubjectTmpl = "matchmaking.match.found.%s"
	matchSubjectWild = "matchmaking.match.found.>"
)

// NATSBus implements MatchmakingBus using NATS JetStream for queueing and subscriptions.
type NATSBus struct {
	js           jetstream.JetStream
	streamsReady bool
	mu           sync.Mutex
}

// NewNATSBus creates a new NATSBus instance.
func NewNATSBus(js jetstream.JetStream) *NATSBus {
	return &NATSBus{js: js}
}

// ensureStreams creates the JetStream streams backing the player queue and the
// per-player match subjects if they do not already exist.
func (b *NATSBus) ensureStreams(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.streamsReady {
		return nil
	}
	if _, err := b.js.CreateStream(ctx, jetstream.StreamConfig{
		Name:     queueStreamName,
		Subjects: []string{queueSubject},
	}); err != nil && !errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return err
	}
	if _, err := b.js.CreateStream(ctx, jetstream.StreamConfig{
		Name:     matchStreamName,
		Subjects: []string{matchSubjectWild},
	}); err != nil && !errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return err
	}
	b.streamsReady = true
	return nil
}

// EnqueuePlayer adds a player to the matchmaking queue in JetStream.
func (b *NATSBus) EnqueuePlayer(ctx context.Context, player Player) error {
	if err := b.ensureStreams(ctx); err != nil {
		return err
	}
	data, err := json.Marshal(player)
	if err != nil {
		return err
	}
	_, err = b.js.Publish(ctx, queueSubject, data)
	return err
}

// DequeuePlayer removes and returns the next available player from the matchmaking queue.
func (b *NATSBus) DequeuePlayer(ctx context.Context) (Player, error) {
	// This is a placeholder for actual JetStream pull/consume logic.
	// In a real implementation, we'd use a consumer to pull messages.
	return Player{}, fmt.Errorf("not implemented: NATSBus.DequeuePlayer")
}

// PublishMatch publishes a match result to all players in the match.
func (b *NATSBus) PublishMatch(ctx context.Context, match Match) error {
	if err := b.ensureStreams(ctx); err != nil {
		return err
	}
	for _, party := range match.Parties {
		for _, player := range party {
			subject := fmt.Sprintf(matchSubjectTmpl, player.ID)
			data, err := json.Marshal(match)
			if err != nil {
				return err
			}
			_, err = b.js.Publish(ctx, subject, data)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// SubscribeMatch subscribes to a per-player subject and returns a channel of matches.
func (b *NATSBus) SubscribeMatch(ctx context.Context, playerID string) (<-chan Match, error) {
	ch := make(chan Match, 1)

	go func() {
		defer close(ch)
		// This is a placeholder for actual JetStream subscription logic.
		// In a real implementation, we'd use a durable or ephemeral consumer.
	}()

	return ch, nil
}

// RemovePlayer removes a specific player from the queue. For NATS JetStream this is a best-effort
// no-op since message deletion requires consumer-level operations; the Valkey stub also no-ops.
func (b *NATSBus) RemovePlayer(ctx context.Context, playerID string) error {
	_ = ctx
	// Placeholder: real impl would delete the specific message from the JetStream queue.
	return nil
}

// ListQueuedPlayers returns the players currently waiting on the queue by reading the
// queue stream directly. It does not consume or acknowledge messages, so they remain
// available to the worker. Note: while the worker's dequeue is a stub, the stream is
// not purged after dequeue, so this returns every enqueued player.
func (b *NATSBus) ListQueuedPlayers(ctx context.Context) ([]Player, error) {
	if err := b.ensureStreams(ctx); err != nil {
		return nil, err
	}
	stream, err := b.js.Stream(ctx, queueStreamName)
	if err != nil {
		return nil, err
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return nil, err
	}
	if info.State.Msgs == 0 {
		return []Player{}, nil
	}
	players := make([]Player, 0, info.State.Msgs)
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq; seq++ {
		msg, err := stream.GetMsg(ctx, seq)
		if err != nil {
			continue // sequence deleted or otherwise unavailable
		}
		var p Player
		if err := json.Unmarshal(msg.Data, &p); err != nil {
			continue // skip malformed entries
		}
		players = append(players, p)
	}
	return players, nil
}
