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
	// Per-queue player queue: one JetStream stream and subject per queue.
	// Subject scoping makes cross-queue consumption impossible by
	// construction — a dequeue reads only its own queue's stream (design D7).
	playerStreamNameTmpl   = "matchmaking-players-%s"
	playerSubjectTmpl      = "matchmaking.players.%s"
	playerConsumerNameTmpl = "players-%s"

	// Per-queue allocation queue: completed matches awaiting a game server
	// allocation, with one stream, subject, and durable pull consumer per
	// queue. Delivery is at-least-once (durable pull consumer), which is why
	// the allocation contract obliges implementations to allocate at most one
	// server per match identity. Consumer names are deterministic and bounded
	// by the queue count.
	allocationStreamNameTmpl   = "matchmaking-allocation-%s"
	allocationSubjectTmpl      = "matchmaking.allocation.%s"
	allocationConsumerNameTmpl = "allocator-%s"
	// allocationFetchMaxWait is how long a dequeue long-polls for a match
	// before reporting the queue empty; it mirrors the NATS default.
	allocationFetchMaxWait = 30 * time.Second
	// playerFetchMaxWait is how long a player dequeue long-polls before
	// reporting the queue empty; it mirrors the allocation window.
	playerFetchMaxWait = 30 * time.Second

	// Per-player result delivery: match results and dissolution signals on
	// per-player subjects. Player identity is queue-agnostic, so these
	// subjects and their stream carry no queue scope.
	matchStreamName      = "matchmaking-matches"
	matchSubjectTmpl     = "matchmaking.match.found.%s"
	matchSubjectWild     = "matchmaking.match.found.>"
	dissolvedSubjectTmpl = "matchmaking.match.dissolved.%s"
	dissolvedSubjectWild = "matchmaking.match.dissolved.>"
)

// ErrNoMatchesAwaitingAllocation is reported by
// DequeueMatchAwaitingAllocation when the allocation queue is empty: the
// dequeue long-poll waited out its window without a match arriving. Callers
// treat it as "nothing to do" and dequeue again.
var ErrNoMatchesAwaitingAllocation = errors.New("no matches awaiting allocation")

// ErrNoPlayersQueued is reported by DequeuePlayer when the queue is empty:
// the dequeue long-poll waited out its window without a player arriving.
// Callers treat it as "nothing to do" and dequeue again.
var ErrNoPlayersQueued = errors.New("no players queued")

// NATSBus implements MatchmakingBus using NATS JetStream for queueing and
// subscriptions. Player and allocation queues are scoped per queue id (design
// D7): each queue gets its own player stream, allocation stream, and durable
// allocation consumer, so cross-queue consumption is impossible by
// construction. Per-player match delivery is queue-agnostic.
type NATSBus struct {
	js               jetstream.JetStream
	mu               sync.Mutex
	readyQueues      map[string]struct{} // queues whose streams and consumers exist
	matchStreamReady bool
	allocFetchWait   time.Duration
	playerFetchWait  time.Duration
}

// NewNATSBus creates a new NATSBus instance.
func NewNATSBus(js jetstream.JetStream) *NATSBus {
	return &NATSBus{
		js:              js,
		readyQueues:     make(map[string]struct{}),
		allocFetchWait:  allocationFetchMaxWait,
		playerFetchWait: playerFetchMaxWait,
	}
}

// playerStream returns the JetStream stream name for a queue's player queue.
func playerStream(queueID string) string {
	return fmt.Sprintf(playerStreamNameTmpl, queueID)
}

// allocationStream returns the JetStream stream name for a queue's allocation
// queue.
func allocationStream(queueID string) string {
	return fmt.Sprintf(allocationStreamNameTmpl, queueID)
}

// ensureStreams creates the JetStream streams backing the queue's player
// queue and its allocation queue if they do not already exist, and
// establishes the queue's durable player and allocation pull consumers. It
// is idempotent per queue: repeat calls are no-ops once that queue's streams
// are ready, and stream creation tolerates an already-existing stream. The
// per-player match stream is created separately (ensureMatchStream) and is
// shared across queues, since player identity is queue-agnostic.
func (b *NATSBus) ensureStreams(ctx context.Context, queueID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.readyQueues[queueID]; ok {
		return nil
	}

	// The queue's player stream.
	if _, err := b.js.CreateStream(ctx, jetstream.StreamConfig{
		Name:     playerStream(queueID),
		Subjects: []string{fmt.Sprintf(playerSubjectTmpl, queueID)},
	}); err != nil && !errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return err
	}
	// The queue's player pull consumer: durable and deterministic, so a fleet
	// worker restart re-attaches to the same consumer.
	if _, err := b.js.CreateOrUpdateConsumer(ctx, playerStream(queueID), jetstream.ConsumerConfig{
		Durable:   fmt.Sprintf(playerConsumerNameTmpl, queueID),
		AckPolicy: jetstream.AckExplicitPolicy,
	}); err != nil {
		return err
	}

	// The queue's allocation stream.
	if _, err := b.js.CreateStream(ctx, jetstream.StreamConfig{
		Name:     allocationStream(queueID),
		Subjects: []string{fmt.Sprintf(allocationSubjectTmpl, queueID)},
	}); err != nil && !errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return err
	}
	// The allocation queue's pull consumer is durable and shared by every
	// allocator worker for this queue: JetStream spreads messages across
	// instances, so each queued match is allocated once per fleet.
	if _, err := b.js.CreateOrUpdateConsumer(ctx, allocationStream(queueID), jetstream.ConsumerConfig{
		Durable:   fmt.Sprintf(allocationConsumerNameTmpl, queueID),
		AckPolicy: jetstream.AckExplicitPolicy,
	}); err != nil {
		return err
	}

	b.readyQueues[queueID] = struct{}{}
	return nil
}

// EnqueuePlayer adds a player to the given queue's matchmaking queue in
// JetStream, scoped to that queue's subject.
func (b *NATSBus) EnqueuePlayer(ctx context.Context, queueID string, player Player) error {
	if err := b.ensureStreams(ctx, queueID); err != nil {
		return err
	}
	data, err := json.Marshal(player)
	if err != nil {
		return err
	}
	_, err = b.js.Publish(ctx, fmt.Sprintf(playerSubjectTmpl, queueID), data)
	return err
}

// DequeuePlayer removes and returns the next available player from the given
// queue's matchmaking queue. It long-polls the queue's durable pull consumer
// and acknowledges the player once decoded, so a dequeued player is not handed
// to another worker.
func (b *NATSBus) DequeuePlayer(ctx context.Context, queueID string) (Player, error) {
	if err := b.ensureStreams(ctx, queueID); err != nil {
		return Player{}, err
	}
	consumer, err := b.js.CreateOrUpdateConsumer(ctx, playerStream(queueID), jetstream.ConsumerConfig{
		Durable:   fmt.Sprintf(playerConsumerNameTmpl, queueID),
		AckPolicy: jetstream.AckExplicitPolicy,
	})
	if err != nil {
		return Player{}, err
	}
	batch, err := consumer.Fetch(1, jetstream.FetchMaxWait(b.playerFetchWait))
	if err != nil {
		return Player{}, err
	}
	select {
	case msg, ok := <-batch.Messages():
		if !ok {
			// The batch ended without a message: either the long-poll window
			// elapsed with an empty queue, or the fetch failed. Surface a real
			// failure; an empty window is "nothing to do".
			if err := batch.Error(); err != nil {
				return Player{}, err
			}
			return Player{}, ErrNoPlayersQueued
		}
		var player Player
		if err := json.Unmarshal(msg.Data(), &player); err != nil {
			// Malformed entry: skip it rather than wedge the queue.
			_ = msg.Nak()
			return Player{}, fmt.Errorf("decode queued player: %w", err)
		}
		if err := msg.Ack(); err != nil {
			return Player{}, err
		}
		return player, nil
	case <-ctx.Done():
		return Player{}, ctx.Err()
	}
}

// PublishMatch publishes a match result to all players in the match, on each
// player's per-player subject (queue-agnostic).
func (b *NATSBus) PublishMatch(ctx context.Context, match Match) error {
	if err := b.ensureMatchStream(ctx); err != nil {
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
	if err := b.ensureMatchStream(ctx); err != nil {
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

// ensureMatchStream creates the shared per-player match stream if it does not
// already exist. It is idempotent and guarded by the bus's readiness state.
func (b *NATSBus) ensureMatchStream(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.matchStreamReady {
		return nil
	}
	if _, err := b.js.CreateStream(ctx, jetstream.StreamConfig{
		Name:     matchStreamName,
		Subjects: []string{matchSubjectWild, dissolvedSubjectWild},
	}); err != nil && !errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return err
	}
	b.matchStreamReady = true
	return nil
}

// EnqueueMatchAwaitingAllocation adds a completed match to the given queue's
// allocation queue, serialized with the bus's JSON payload convention and
// scoped to that queue's subject.
func (b *NATSBus) EnqueueMatchAwaitingAllocation(ctx context.Context, queueID string, match Match) error {
	if err := b.ensureStreams(ctx, queueID); err != nil {
		return err
	}
	data, err := json.Marshal(match)
	if err != nil {
		return err
	}
	_, err = b.js.Publish(ctx, fmt.Sprintf(allocationSubjectTmpl, queueID), data)
	return err
}

// DequeueMatchAwaitingAllocation removes and returns the next match awaiting
// allocation from the given queue's allocation queue. It long-polls the
// queue's durable pull consumer (the consumer shared across that queue's
// allocator workers) and acknowledges the match once decoded, so a dequeued
// match is not handed to another worker.
func (b *NATSBus) DequeueMatchAwaitingAllocation(ctx context.Context, queueID string) (Match, error) {
	if err := b.ensureStreams(ctx, queueID); err != nil {
		return Match{}, err
	}
	consumer, err := b.js.CreateOrUpdateConsumer(ctx, allocationStream(queueID), jetstream.ConsumerConfig{
		Durable:   fmt.Sprintf(allocationConsumerNameTmpl, queueID),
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
// match events: match results and dissolution signals. Player identity is
// queue-agnostic, so no queue scope is needed.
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

// RemovePlayer removes a specific player from the given queue's queue. For
// NATS JetStream this is a best-effort no-op since message deletion requires
// consumer-level operations; the Valkey stub also no-ops.
func (b *NATSBus) RemovePlayer(ctx context.Context, queueID string, playerID string) error {
	_ = ctx
	_ = queueID
	// Placeholder: real impl would delete the specific message from the JetStream queue.
	return nil
}

// ListQueuedPlayers returns the players currently waiting on the given queue's
// queue by reading that queue's stream directly. It does not consume or
// acknowledge messages, so they remain available to the worker. Note: while
// the worker's dequeue long-polls via a consumer, the stream is not purged
// after dequeue, so this returns every enqueued player.
func (b *NATSBus) ListQueuedPlayers(ctx context.Context, queueID string) ([]Player, error) {
	if err := b.ensureStreams(ctx, queueID); err != nil {
		return nil, err
	}
	stream, err := b.js.Stream(ctx, playerStream(queueID))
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
