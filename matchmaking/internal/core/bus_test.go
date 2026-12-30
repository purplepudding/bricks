package core

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Compile-time checks that both bus implementations satisfy the interface.
var (
	_ MatchmakingBus = (*NATSBus)(nil)
	_ MatchmakingBus = (*ValkeyBus)(nil)
)

func newEmbeddedJetStream(t *testing.T) (*NATSBus, *nats.Conn) {
	t.Helper()
	opts := natsserver.DefaultTestOptions
	opts.Port = -1 // random port to avoid clashes with a locally running NATS
	opts.JetStream = true
	opts.StoreDir = t.TempDir()
	srv := natsserver.RunServer(&opts)
	t.Cleanup(srv.Shutdown)

	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	js, err := jetstream.New(nc)
	require.NoError(t, err)

	return NewNATSBus(js), nc
}

// TestNATSBus_EnqueuePlayerAddsToQueueStream verifies enqueueing a player
// publishes it onto the matchmaking.players queue stream.
func TestNATSBus_EnqueuePlayerAddsToQueueStream(t *testing.T) {
	bus, nc := newEmbeddedJetStream(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Observe the queue subject directly.
	sub, err := nc.SubscribeSync(queueSubject)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	player := Player{ID: "player-1", State: PlayerWaiting, CreatedAt: time.Now()}
	require.NoError(t, bus.EnqueuePlayer(ctx, player))

	msg, err := sub.NextMsg(5 * time.Second)
	require.NoError(t, err)

	var got Player
	require.NoError(t, json.Unmarshal(msg.Data, &got))
	assert.Equal(t, player.ID, got.ID)
	assert.Equal(t, PlayerWaiting, got.State)

	// The queue stream must exist and hold the message.
	stream, err := bus.js.Stream(ctx, queueStreamName)
	require.NoError(t, err)
	info, err := stream.Info(ctx)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), info.State.Msgs)
}

// TestNATSBus_PublishMatchDeliversToPlayerSubject verifies a published match
// is delivered on the per-player subject matchmaking.match.found.{playerID}.
func TestNATSBus_PublishMatchDeliversToPlayerSubject(t *testing.T) {
	bus, nc := newEmbeddedJetStream(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sub, err := nc.SubscribeSync(fmt.Sprintf(matchSubjectTmpl, "player-1"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	player := Player{ID: "player-1", State: PlayerMatched}
	match := Match{
		MatchId: "match-1",
		Parties: [][]Player{{player}},
		Server:  Server{Name: "server-a", Address: "10.0.0.1:7777"},
	}
	require.NoError(t, bus.PublishMatch(ctx, match))

	msg, err := sub.NextMsg(5 * time.Second)
	require.NoError(t, err)

	var got Match
	require.NoError(t, json.Unmarshal(msg.Data, &got))
	assert.Equal(t, "match-1", got.MatchId)
	assert.Equal(t, "server-a", got.Server.Name)
	assert.Equal(t, "10.0.0.1:7777", got.Server.Address)
	require.Len(t, got.Parties, 1)
	assert.Equal(t, "player-1", got.Parties[0][0].ID)
}

// TestNATSBus_SubscribeMatchReturnsChannel verifies the per-player subscription
// returns a channel (stub closes it without delivering a message).
func TestNATSBus_SubscribeMatchReturnsChannel(t *testing.T) {
	bus, _ := newEmbeddedJetStream(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ch, err := bus.SubscribeMatch(ctx, "player-1")
	require.NoError(t, err)

	select {
	case _, ok := <-ch:
		assert.False(t, ok, "stub subscription channel should be closed")
	case <-time.After(time.Second):
		t.Fatal("stub subscription channel was not closed")
	}
}

// TestNATSBus_RemovePlayerIsNoop verifies leaver removal is accepted without error.
func TestNATSBus_RemovePlayerIsNoop(t *testing.T) {
	bus, _ := newEmbeddedJetStream(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, bus.RemovePlayer(ctx, "player-1"))
}

// TestNATSBus_ListQueuedPlayersReturnsEnqueuedPlayers verifies the queue holds
// the players' records: enqueued players are returned with their identity,
// state, and enqueue time, and listing does not consume them.
func TestNATSBus_ListQueuedPlayersReturnsEnqueuedPlayers(t *testing.T) {
	bus, _ := newEmbeddedJetStream(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	enrolledAt := time.Now()
	p1 := Player{ID: "player-1", State: PlayerWaiting, CreatedAt: enrolledAt}
	p2 := Player{ID: "player-2", State: PlayerWaiting, CreatedAt: enrolledAt.Add(time.Second)}
	require.NoError(t, bus.EnqueuePlayer(ctx, p1))
	require.NoError(t, bus.EnqueuePlayer(ctx, p2))

	players, err := bus.ListQueuedPlayers(ctx)
	require.NoError(t, err)
	require.Len(t, players, 2)

	byID := map[string]Player{}
	for _, p := range players {
		byID[p.ID] = p
	}
	require.Contains(t, byID, "player-1")
	require.Contains(t, byID, "player-2")
	assert.Equal(t, PlayerWaiting, byID["player-1"].State)
	assert.WithinDuration(t, enrolledAt, byID["player-1"].CreatedAt, time.Second)

	// Listing is read-only: a second call still sees both players.
	again, err := bus.ListQueuedPlayers(ctx)
	require.NoError(t, err)
	assert.Len(t, again, 2)
}

// TestNATSBus_ListQueuedPlayersEmptyQueue verifies an empty queue lists no players.
func TestNATSBus_ListQueuedPlayersEmptyQueue(t *testing.T) {
	bus, _ := newEmbeddedJetStream(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	players, err := bus.ListQueuedPlayers(ctx)
	require.NoError(t, err)
	assert.Empty(t, players)
}

// TestNATSBus_EnqueueDequeueMatchAwaitingAllocation verifies the allocation
// queue round-trip: an enqueued match is dequeued with its identity, roster,
// and server intact, and an empty queue reports ErrNoMatchesAwaitingAllocation
// rather than wedging.
func TestNATSBus_EnqueueDequeueMatchAwaitingAllocation(t *testing.T) {
	bus, _ := newEmbeddedJetStream(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	player := Player{ID: "player-1", State: PlayerMatched}
	match := Match{
		MatchId: "match-1",
		Parties: [][]Player{{player}},
		Server:  Server{Name: "server-a", Address: "10.0.0.1:7777"},
	}
	require.NoError(t, bus.EnqueueMatchAwaitingAllocation(ctx, match))

	got, err := bus.DequeueMatchAwaitingAllocation(ctx)
	require.NoError(t, err)
	assert.Equal(t, match.MatchId, got.MatchId)
	assert.Equal(t, match.Server.Name, got.Server.Name)
	assert.Equal(t, match.Server.Address, got.Server.Address)
	require.Len(t, got.Parties, 1)
	assert.Equal(t, "player-1", got.Parties[0][0].ID)

	// The queue is drained: the next dequeue waits out its long-poll window
	// and reports the queue empty. A short window keeps the test fast.
	bus.allocFetchWait = 300 * time.Millisecond
	_, err = bus.DequeueMatchAwaitingAllocation(ctx)
	assert.ErrorIs(t, err, ErrNoMatchesAwaitingAllocation)
}

// TestNATSBus_AllocationStreamCreationIsIdempotent verifies a second bus on
// the same JetStream server — as a fleet worker restart or a second allocator
// instance would create — enqueues without error: stream and consumer creation
// tolerate what already exists.
func TestNATSBus_AllocationStreamCreationIsIdempotent(t *testing.T) {
	bus, _ := newEmbeddedJetStream(t)
	// A second bus sharing the same connection/server.
	bus2 := NewNATSBus(bus.js)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, bus.EnqueueMatchAwaitingAllocation(ctx, Match{MatchId: "match-1"}))
	require.NoError(t, bus2.EnqueueMatchAwaitingAllocation(ctx, Match{MatchId: "match-2"}))

	got, err := bus2.DequeueMatchAwaitingAllocation(ctx)
	require.NoError(t, err)
	assert.Contains(t, []string{"match-1", "match-2"}, got.MatchId)
}

// TestNATSBus_PublishMatchDissolvedDeliversToPlayerSubject verifies a
// dissolution signal is delivered on each seated player's per-player subject,
// carrying the dissolved match's identity.
func TestNATSBus_PublishMatchDissolvedDeliversToPlayerSubject(t *testing.T) {
	bus, nc := newEmbeddedJetStream(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sub, err := nc.SubscribeSync(fmt.Sprintf(dissolvedSubjectTmpl, "player-1"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	player := Player{ID: "player-1", State: PlayerMatched}
	match := Match{
		MatchId: "match-1",
		Parties: [][]Player{{player}},
	}
	require.NoError(t, bus.PublishMatchDissolved(ctx, match))

	msg, err := sub.NextMsg(5 * time.Second)
	require.NoError(t, err)

	var got Match
	require.NoError(t, json.Unmarshal(msg.Data, &got))
	assert.Equal(t, "match-1", got.MatchId)
}

// TestValkeyBus_StubSatisfiesInterface exercises the Valkey bus placeholder to
// confirm it compiles and behaves as a no-op stub.
func TestValkeyBus_StubSatisfiesInterface(t *testing.T) {
	bus := NewValkeyBus()
	ctx := context.Background()

	require.NoError(t, bus.EnqueuePlayer(ctx, Player{ID: "player-1"}))
	require.NoError(t, bus.PublishMatch(ctx, Match{MatchId: "match-1"}))
	require.NoError(t, bus.PublishMatchDissolved(ctx, Match{MatchId: "match-1"}))
	require.NoError(t, bus.EnqueueMatchAwaitingAllocation(ctx, Match{MatchId: "match-1"}))
	require.NoError(t, bus.RemovePlayer(ctx, "player-1"))

	players, err := bus.ListQueuedPlayers(ctx)
	require.NoError(t, err)
	assert.Empty(t, players, "Valkey bus stub has no queue and should report it empty")

	ch, err := bus.SubscribeMatch(ctx, "player-1")
	require.NoError(t, err)
	assert.NotNil(t, ch)

	_, err = bus.DequeuePlayer(ctx)
	assert.Error(t, err, "ValkeyBus dequeue is a stub and must report not-implemented")

	_, err = bus.DequeueMatchAwaitingAllocation(ctx)
	assert.Error(t, err, "ValkeyBus allocation dequeue is a stub and must report not-implemented")
}
