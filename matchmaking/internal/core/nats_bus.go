package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

const (
	queueStreamName  = "matchmaking-players"
	queueSubject     = "matchmaking.players"
	matchStreamName  = "matchmaking-matches"
	matchSubjectTmpl = "matchmaking.match.found.%s"
	matchSubjectWild = "matchmaking.match.found.>"

	// Allocation queue: completed matches awaiting a game server allocation.
	// Delivery is at-least-once (durable pull consumer), which is why the
	// allocation contract obliges implementations to allocate at most one
	// server per match identity.
	allocationStreamName   = "matchmaking-allocation"
	allocationSubjectWild  = "matchmaking.allocation.*"
	allocationQueueSubject = "matchmaking.allocation.queue"
	// allocationConsumerName is the durable pull consumer allocator workers
	// share: JetStream spreads messages across instances, so each queued
	// match is allocated exactly once per fleet.
	allocationConsumerName = "allocator"
	// allocationFetchMaxWait is how long a dequeue long-polls for a match
	// before reporting the queue empty; it mirrors the NATS default.
	allocationFetchMaxWait = 30 * time.Second

	dissolvedSubjectTmpl = "matchmaking.match.dissolved.%s"
	dissolvedSubjectWild = "matchmaking.match.dissolved.>"
)

// ErrNoMatchesAwaitingAllocation is reported by
// DequeueMatchAwaitingAllocation when the allocation queue is empty: the
// dequeue long-poll waited out its window without a match arriving. Callers
// treat it as "nothing to do" and dequeue again.
var ErrNoMatchesAwaitingAllocation = errors.New("no matches awaiting allocation")

// NATSBus implements MatchmakingBus using NATS JetStream for queueing and subscriptions.
type NATSBus struct {
	js           jetstream.JetStream
	streamsReady bool
	mu           sync.Mutex

	// allocFetchWait is how long an allocation dequeue long-polls for a
	// match before reporting the queue empty (allocationFetchMaxWait by
	// default).
	allocFetchWait time.Duration
}

// NewNATSBus creates a new NATSBus instance.
func NewNATSBus(js jetstream.JetStream) *NATSBus {
	return &NATSBus{js: js, allocFetchWait: allocationFetchMaxWait}
}

// ensureStreams creates the JetStream streams backing the player queue, the
// per-player match subjects, and the allocation queue if they do not already
// exist, and establishes the allocation queue's durable pull consumer. It is
// idempotent: repeat calls are no-ops once the streams are ready, and stream
// creation tolerates an already-existing stream.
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
	// The match stream carries both per-player delivery paths: match results
	// and dissolution signals.
	if _, err := b.js.CreateStream(ctx, jetstream.StreamConfig{
		Name:     matchStreamName,
		Subjects: []string{matchSubjectWild, dissolvedSubjectWild},
	}); err != nil && !errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return err
	}
	if _, err := b.js.CreateStream(ctx, jetstream.StreamConfig{
		Name:     allocationStreamName,
		Subjects: []string{allocationSubjectWild},
	}); err != nil && !errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return err
	}
	// The allocation queue's pull consumer is durable and shared by every
	// allocator worker in the fleet: JetStream spreads messages across
	// instances, so each queued match is allocated once per fleet.
	if _, err := b.js.CreateOrUpdateConsumer(ctx, allocationStreamName, jetstream.ConsumerConfig{
		Durable:   allocationConsumerName,
		AckPolicy: jetstream.AckExplicitPolicy,
	}); err != nil {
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

// PublishMatchDissolved signals the dissolution of a match to all players in
// it: the match's payload is published to each player's per-player dissolution
// subject, alongside the match-found delivery path.
func (b *NATSBus) PublishMatchDissolved(ctx context.Context, match Match) error {
	if err := b.ensureStreams(ctx); err != nil {
		return err
	}
	for _, party := range match.Parties {
		for _, player := range party {
			subject := fmt.Sprintf(dissolvedSubjectTmpl, player.ID)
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

// EnqueueMatchAwaitingAllocation adds a completed match to the allocation
// queue, serialized with the bus's JSON payload convention.
func (b *NATSBus) EnqueueMatchAwaitingAllocation(ctx context.Context, match Match) error {
	if err := b.ensureStreams(ctx); err != nil {
		return err
	}
	data, err := json.Marshal(match)
	if err != nil {
		return err
	}
	_, err = b.js.Publish(ctx, allocationQueueSubject, data)
	return err
}

// DequeueMatchAwaitingAllocation removes and returns the next match awaiting
// allocation. It long-polls the queue's durable pull consumer (the same
// consumer shared across the fleet) and acknowledges the match once decoded,
// so a dequeued match is not handed to another worker.
func (b *NATSBus) DequeueMatchAwaitingAllocation(ctx context.Context) (Match, error) {
	if err := b.ensureStreams(ctx); err != nil {
		return Match{}, err
	}
	consumer, err := b.js.CreateOrUpdateConsumer(ctx, allocationStreamName, jetstream.ConsumerConfig{
		Durable:   allocationConsumerName,
		AckPolicy: jetstream.AckExplicitPolicy,
	})
	if err != nil {
		return Match{}, err
	}
	batch, err := consumer.Fetch(1, jetstream.FetchMaxWait(b.allocFetchWait))
	if err != nil {
		return Match{}, err
	}
	select {
	case msg, ok := <-batch.Messages():
		if !ok {
			// The batch ended without a message: either the long-poll window
			// elapsed with an empty queue, or the fetch failed. Surface a real
			// failure; an empty window is "nothing to do".
			if err := batch.Error(); err != nil {
				return Match{}, err
			}
			return Match{}, ErrNoMatchesAwaitingAllocation
		}
		var match Match
		if err := json.Unmarshal(msg.Data(), &match); err != nil {
			// Malformed entry: skip it rather than wedge the queue.
			_ = msg.Nak()
			return Match{}, fmt.Errorf("decode queued match: %w", err)
		}
		if err := msg.Ack(); err != nil {
			return Match{}, err
		}
		return match, nil
	case <-ctx.Done():
		return Match{}, ctx.Err()
	}
}

// SubscribeMatch subscribes to a per-player subject and returns a channel of
// match events: match results and dissolution signals.
func (b *NATSBus) SubscribeMatch(ctx context.Context, playerID string) (<-chan MatchEvent, error) {
	ch := make(chan MatchEvent, 1)

	go func() {
		defer close(ch)
		// This is a placeholder for actual JetStream subscription logic.
		// In a real implementation, we'd use a durable or ephemeral consumer
		// over the per-player match-found and match-dissolved subjects.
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
