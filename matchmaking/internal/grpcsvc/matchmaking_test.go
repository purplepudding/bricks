package grpcsvc

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	matchmakingv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

// enrollment records what a matchmaker was asked to enroll.
type enrollment struct {
	called       bool
	queueID      string
	playerID     string
	externalData []byte
}

// fakeMatchmaker records the enrollment it receives and never delivers a
// decision: the request stream waits on the bus subscription, which the test
// drives directly.
type fakeMatchmaker struct {
	mu  sync.Mutex
	got enrollment
}

func (f *fakeMatchmaker) RequestMatch(_ context.Context, queueID string, playerID string, externalData []byte) (<-chan []core.Player, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = enrollment{called: true, queueID: queueID, playerID: playerID, externalData: externalData}
	return make(chan []core.Player), nil // never delivers
}

// enrollment returns the enrollment the fake received; called reports whether
// the matchmaker was invoked at all.
func (f *fakeMatchmaker) enrollment() enrollment {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.got
}

// fakeRegistry is a QueueRegistry over a fixed set of configured queue ids.
type fakeRegistry struct {
	queues map[string]struct{}
}

func (r fakeRegistry) Has(queueID string) bool {
	_, ok := r.queues[queueID]
	return ok
}

// emptyRegistry configures no queues: enrollment is only accepted on the
// default queue, which the enrollment path reaches without consulting the
// registry (design D10).
var emptyRegistry = fakeRegistry{}

// removedPlayer records a leaver cleanup: the queue and player removed.
type removedPlayer struct {
	queueID  string
	playerID string
}

// fakeBus serves one pre-created event channel: SubscribeMatch hands it to
// the service, and the test pushes match/dissolution events into it. Events
// pushed before the subscription is made are buffered and delivered in order.
type fakeBus struct {
	events chan core.MatchEvent

	mu      sync.Mutex
	removed []removedPlayer
}

var _ core.MatchmakingBus = (*fakeBus)(nil)

func (f *fakeBus) EnqueuePlayer(context.Context, string, core.Player) error { return nil }

func (f *fakeBus) DequeuePlayer(context.Context, string) (core.Player, error) {
	return core.Player{}, nil
}

func (f *fakeBus) PublishMatch(context.Context, core.Match) error { return nil }

func (f *fakeBus) PublishMatchDissolved(context.Context, core.Match) error { return nil }

func (f *fakeBus) SubscribeMatch(context.Context, string) (<-chan core.MatchEvent, error) {
	return f.events, nil
}

func (f *fakeBus) EnqueueMatchAwaitingAllocation(context.Context, string, core.Match) error {
	return nil
}

func (f *fakeBus) DequeueMatchAwaitingAllocation(context.Context, string) (core.Match, error) {
	return core.Match{}, nil
}

func (f *fakeBus) RemovePlayer(_ context.Context, queueID string, playerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, removedPlayer{queueID: queueID, playerID: playerID})
	return nil
}

// removedPlayers returns a snapshot of the leaver cleanups received.
func (f *fakeBus) removedPlayers() []removedPlayer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]removedPlayer(nil), f.removed...)
}

func (f *fakeBus) ListQueuedPlayers(context.Context, string) ([]core.Player, error) {
	return nil, nil
}

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

// playerToken builds the JWT the service's extractPlayerID accepts: an
// HS256 token signed with the service's hardcoded key carrying a player_id
// claim.
func playerToken(t *testing.T, playerID string) string {
	t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256,
		jwt.MapClaims{"player_id": playerID}).SignedString([]byte("secret"))
	require.NoError(t, err)
	return token
}

// serveMatchmaking serves the matchmaking service over bufconn with the given
// fakes and returns an authenticated client plus a per-request context (with
// its cancel, so a test can simulate a client disconnect).
func serveMatchmaking(t *testing.T, matchmaker *fakeMatchmaker, bus *fakeBus, reg QueueRegistry) (matchmakingv1.MatchmakingServiceClient, context.Context, context.CancelFunc) {
	t.Helper()

	srv := grpc.NewServer()
	matchmakingv1.RegisterMatchmakingServiceServer(srv, NewMatchmakingService(matchmaker, bus, reg))

	lis := bufconn.Listen(1024 * 1024)
	go func() { _ = srv.Serve(lis) }()

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
		srv.GracefulStop()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+playerToken(t, "p1"))

	return matchmakingv1.NewMatchmakingServiceClient(conn), ctx, cancel
}

// openRequestStream opens an authenticated RequestMatch stream for the given
// player. The stream's first response is the awaiting-match signal; the caller
// drives the bus's event channel to advance the flow.
func openRequestStream(t *testing.T, matchmaker *fakeMatchmaker, bus *fakeBus, reg QueueRegistry) (matchmakingv1.MatchmakingService_RequestMatchClient, context.Context) {
	t.Helper()

	cli, ctx, _ := serveMatchmaking(t, matchmaker, bus, reg)

	stream, err := cli.RequestMatch(ctx, &matchmakingv1.RequestMatchRequest{})
	require.NoError(t, err)

	// The stream opens with the awaiting-match signal.
	resp, err := stream.Recv()
	require.NoError(t, err)
	assert.NotNil(t, resp.GetAwaitingMatch(), "stream must open with an awaiting-match signal")

	return stream, ctx
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestRequestMatch_MatchFoundCarriesServer verifies the player-facing
// delivery of an allocated match: a match event with a server on the bus
// subscription arrives as MatchFound carrying the match id, the seated
// players, and the server's name and address.
func TestRequestMatch_MatchFoundCarriesServer(t *testing.T) {
	bus := &fakeBus{events: make(chan core.MatchEvent, 4)}
	stream, _ := openRequestStream(t, &fakeMatchmaker{}, bus, emptyRegistry)

	bus.events <- core.MatchEvent{
		Match: core.Match{
			MatchId: "m1",
			Teams:   []core.TeamSeats{{Players: []core.Player{{ID: "p1"}, {ID: "p2"}}}},
			Server:  core.Server{Name: "server-a", Address: "10.0.0.1:7777"},
		},
	}

	resp, err := stream.Recv()
	require.NoError(t, err)
	found := resp.GetMatchFound()
	require.NotNil(t, found, "the match event must arrive as MatchFound")
	assert.Equal(t, "m1", found.MatchId)
	assert.Len(t, found.Players, 2)
	require.NotNil(t, found.Server, "the allocated server must be carried on MatchFound")
	assert.Equal(t, "server-a", found.Server.Name)
	assert.Equal(t, "10.0.0.1:7777", found.Server.Address)

	// The stream closes after the result: the player's server wait is over.
	_, err = stream.Recv()
	assert.ErrorIs(t, err, io.EOF)
}

// TestRequestMatch_MatchFoundCarriesTeamLabels verifies every MatchFound
// player entry carries the team label the player is seated in: a match
// formed on the queue's teams tells each player where it sits. Players
// seated without a team (the teamless match shape) carry an empty label.
func TestRequestMatch_MatchFoundCarriesTeamLabels(t *testing.T) {
	bus := &fakeBus{events: make(chan core.MatchEvent, 4)}
	stream, _ := openRequestStream(t, &fakeMatchmaker{}, bus, emptyRegistry)

	bus.events <- core.MatchEvent{
		Match: core.Match{
			MatchId: "m1",
			Teams: []core.TeamSeats{
				{Label: "red", Players: []core.Player{{ID: "p1", TeamLabel: "red"}, {ID: "p2", TeamLabel: "red"}}},
				{Label: "blue", Players: []core.Player{{ID: "p3", TeamLabel: "blue"}}},
				{Label: "solo", Players: []core.Player{{ID: "p4"}}},
			},
		},
	}

	resp, err := stream.Recv()
	require.NoError(t, err)
	found := resp.GetMatchFound()
	require.NotNil(t, found, "the match event must arrive as MatchFound")
	assert.Equal(t, "m1", found.MatchId)

	// Every player entry carries its team label; the player seated without
	// a team carries an empty one.
	labels := map[string]string{}
	for _, p := range found.Players {
		labels[p.Id] = p.TeamLabel
	}
	assert.Equal(t, map[string]string{"p1": "red", "p2": "red", "p3": "blue", "p4": ""}, labels)

	// The stream closes after the result: the player's server wait is over.
	_, err = stream.Recv()
	assert.ErrorIs(t, err, io.EOF)
}

// TestRequestMatch_DissolvedThenRematchOnOneStream verifies the dissolution
// flow on a single stream: a dissolution event arrives as MatchDissolved and
// the stream stays open; the player's next match — after being re-enqueued by
// the allocator worker — arrives on the same subscription as MatchFound. No
// client reconnect is required.
func TestRequestMatch_DissolvedThenRematchOnOneStream(t *testing.T) {
	bus := &fakeBus{events: make(chan core.MatchEvent, 4)}
	stream, _ := openRequestStream(t, &fakeMatchmaker{}, bus, emptyRegistry)

	// The match the player was seated in dissolves (allocation failed):
	// the player has been re-enqueued and the stream keeps waiting.
	bus.events <- core.MatchEvent{Dissolved: true, Match: core.Match{MatchId: "m0"}}

	resp, err := stream.Recv()
	require.NoError(t, err, "the dissolution must not close the stream")
	dissolved := resp.GetMatchDissolved()
	require.NotNil(t, dissolved, "the dissolution event must arrive as MatchDissolved")
	assert.Equal(t, "m0", dissolved.MatchId)
	assert.Nil(t, resp.GetMatchFound(), "a dissolution is not a match result")

	// The player's next match arrives on the same stream, carrying the
	// allocated server.
	bus.events <- core.MatchEvent{
		Match: core.Match{
			MatchId: "m1",
			Teams:   []core.TeamSeats{{Players: []core.Player{{ID: "p1"}}}},
			Server:  core.Server{Name: "server-a", Address: "10.0.0.1:7777"},
		},
	}

	resp, err = stream.Recv()
	require.NoError(t, err)
	found := resp.GetMatchFound()
	require.NotNil(t, found, "the rematch must arrive as MatchFound on the same stream")
	assert.Equal(t, "m1", found.MatchId)
	require.NotNil(t, found.Server)
	assert.Equal(t, "server-a", found.Server.Name)

	_, err = stream.Recv()
	assert.ErrorIs(t, err, io.EOF, "the stream closes after the rematch result")
}

// TestRequestMatch_StubEventSendsEmptyMatchFoundAndCloses pins the stub
// subscription's behavior: the in-memory stub ends its subscription without
// delivering, so the zero-value event sends an empty MatchFound and closes
// the stream — the enrollment flow's existing behavior the integration tests
// rely on (EOF after the request).
func TestRequestMatch_StubEventSendsEmptyMatchFoundAndCloses(t *testing.T) {
	bus := &fakeBus{events: make(chan core.MatchEvent, 1)}
	stream, _ := openRequestStream(t, &fakeMatchmaker{}, bus, emptyRegistry)

	// The stub closes its subscription channel: the zero-value event arrives.
	close(bus.events)

	resp, err := stream.Recv()
	require.NoError(t, err)
	found := resp.GetMatchFound()
	require.NotNil(t, found)
	assert.Empty(t, found.MatchId)
	assert.Nil(t, found.Server, "an unassigned match carries no server")

	_, err = stream.Recv()
	assert.ErrorIs(t, err, io.EOF)
}

// ---------------------------------------------------------------------------
// Enrollment validation (designs D9/D10)
// ---------------------------------------------------------------------------

// TestRequestMatch_QueueValidationMatrix verifies the enrollment validation:
// an empty queue id enrolls on the default queue without consulting the
// registry, a configured queue enrolls on it, an unknown queue is rejected
// with INVALID_ARGUMENT, and the opaque blob is capped at 64 KiB — above the
// cap the enrollment is rejected and nothing is enqueued.
func TestRequestMatch_QueueValidationMatrix(t *testing.T) {
	const atCap = maxExternalDataSize

	tests := []struct {
		name         string
		queueID      string
		externalData []byte
		wantErr      codes.Code // codes.OK when the enrollment succeeds
		wantQueueID  string     // queue the matchmaker was asked to enroll on
	}{
		{
			name:        "empty queue id enrolls on the default queue",
			queueID:     "",
			wantErr:     codes.OK,
			wantQueueID: registry.DefaultQueueID,
		},
		{
			name:        "configured queue enrolls on it",
			queueID:     "arena",
			wantErr:     codes.OK,
			wantQueueID: "arena",
		},
		{
			name:    "unknown queue is rejected",
			queueID: "no-such-queue",
			wantErr: codes.InvalidArgument,
		},
		{
			name:         "absent blob is fine",
			queueID:      "arena",
			externalData: nil,
			wantErr:      codes.OK,
			wantQueueID:  "arena",
		},
		{
			name:         "blob at the cap is accepted",
			queueID:      "arena",
			externalData: bytes.Repeat([]byte("x"), atCap),
			wantErr:      codes.OK,
			wantQueueID:  "arena",
		},
		{
			name:         "blob above the cap is rejected",
			queueID:      "arena",
			externalData: bytes.Repeat([]byte("x"), atCap+1),
			wantErr:      codes.InvalidArgument,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			matchmaker := &fakeMatchmaker{}
			bus := &fakeBus{events: make(chan core.MatchEvent, 1)}
			cli, ctx, _ := serveMatchmaking(t, matchmaker, bus,
				fakeRegistry{queues: map[string]struct{}{"arena": {}}})

			stream, err := cli.RequestMatch(ctx, &matchmakingv1.RequestMatchRequest{
				QueueId:      tt.queueID,
				ExternalData: tt.externalData,
			})
			require.NoError(t, err)

			resp, err := stream.Recv()
			if tt.wantErr != codes.OK {
				require.Error(t, err, "the enrollment must be rejected")
				s, _ := status.FromError(err)
				assert.Equal(t, tt.wantErr, s.Code())
				assert.False(t, matchmaker.enrollment().called, "a rejected enrollment must not reach the matchmaker")
				return
			}

			require.NoError(t, err)
			assert.NotNil(t, resp.GetAwaitingMatch(), "the enrollment must open with an awaiting-match signal")
			got := matchmaker.enrollment()
			assert.True(t, got.called)
			assert.Equal(t, tt.wantQueueID, got.queueID, "the matchmaker must receive the resolved queue id")
			assert.Equal(t, tt.externalData, got.externalData, "the blob must ride the enrollment untouched")
		})
	}
}

// TestRequestMatch_LeaverCleanupUsesEnrolledQueue verifies the client-
// disconnect path removes the player from the queue they enrolled on: the
// queue-scoped bus can only clean up with the queue id, which the enrollment
// path now resolves.
func TestRequestMatch_LeaverCleanupUsesEnrolledQueue(t *testing.T) {
	matchmaker := &fakeMatchmaker{}
	bus := &fakeBus{events: make(chan core.MatchEvent, 1)}
	cli, ctx, cancel := serveMatchmaking(t, matchmaker, bus,
		fakeRegistry{queues: map[string]struct{}{"arena": {}}})

	stream, err := cli.RequestMatch(ctx, &matchmakingv1.RequestMatchRequest{QueueId: "arena"})
	require.NoError(t, err)

	// The stream opens with the awaiting-match signal.
	resp, err := stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp.GetAwaitingMatch())

	// The client disconnects: the handler must clean the player up from the
	// queue it enrolled on.
	cancel()

	// The cleanup runs as the handler unwinds; give it a bounded wait.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if removed := bus.removedPlayers(); len(removed) > 0 {
			assert.Equal(t, "arena", removed[0].queueID, "the leaver must be removed from the enrolled queue")
			assert.Equal(t, "p1", removed[0].playerID)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the leaver was never removed from its queue")
}
