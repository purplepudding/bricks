package grpcsvc

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	matchmakingv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

// fakeMatchmaker never delivers a decision: the request stream waits on the
// bus subscription, which the test drives directly.
type fakeMatchmaker struct{}

func (fakeMatchmaker) RequestMatch(_ context.Context, _, _ string) (<-chan []core.Player, error) {
	return make(chan []core.Player), nil // never delivers
}

// fakeBus serves one pre-created event channel: SubscribeMatch hands it to
// the service, and the test pushes match/dissolution events into it. Events
// pushed before the subscription is made are buffered and delivered in order.
type fakeBus struct {
	events chan core.MatchEvent

	mu      sync.Mutex
	removed []string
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

func (f *fakeBus) RemovePlayer(_ context.Context, _, playerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, playerID)
	return nil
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

// openRequestStream serves the matchmaking service over bufconn and opens an
// authenticated RequestMatch stream for the given player. The stream's first
// response is the awaiting-match signal; the caller drives the bus's event
// channel to advance the flow.
func openRequestStream(t *testing.T, bus *fakeBus) (matchmakingv1.MatchmakingService_RequestMatchClient, context.Context) {
	t.Helper()

	srv := grpc.NewServer()
	matchmakingv1.RegisterMatchmakingServiceServer(srv, NewMatchmakingService(fakeMatchmaker{}, bus))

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

	client := matchmakingv1.NewMatchmakingServiceClient(conn)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+playerToken(t, "p1"))

	stream, err := client.RequestMatch(ctx, &matchmakingv1.RequestMatchRequest{})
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
	stream, _ := openRequestStream(t, bus)

	bus.events <- core.MatchEvent{
		Match: core.Match{
			MatchId: "m1",
			Parties: [][]core.Player{
				{{ID: "p1"}, {ID: "p2"}},
			},
			Server: core.Server{Name: "server-a", Address: "10.0.0.1:7777"},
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

// TestRequestMatch_DissolvedThenRematchOnOneStream verifies the dissolution
// flow on a single stream: a dissolution event arrives as MatchDissolved and
// the stream stays open; the player's next match — after being re-enqueued by
// the allocator worker — arrives on the same subscription as MatchFound. No
// client reconnect is required.
func TestRequestMatch_DissolvedThenRematchOnOneStream(t *testing.T) {
	bus := &fakeBus{events: make(chan core.MatchEvent, 4)}
	stream, _ := openRequestStream(t, bus)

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
			Parties: [][]core.Player{{{ID: "p1"}}},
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
	stream, _ := openRequestStream(t, bus)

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
