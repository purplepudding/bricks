package external

import (
	"context"
	"net"
	"testing"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// newBufconnConn serves srv over an in-process bufconn listener and returns
// a client connection dialed into it. The server is stopped when the test
// ends.
func newBufconnConn(t *testing.T, srv *grpc.Server) *grpc.ClientConn {
	t.Helper()

	lis := bufconn.Listen(1024 * 1024)

	go func() {
		_ = srv.Serve(lis)
	}()

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = conn.Close()
		srv.GracefulStop()
	})
	return conn
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// TestA1Server_SubmitPlayerOverBufconn verifies the A1 pattern: a player
// submitted over bufconn receives a ProposedMatchUpdate, and a pool snapshot
// pushed through SyncPool becomes the fill target for the next submission.
func TestA1Server_SubmitPlayerOverBufconn(t *testing.T) {
	srv := grpc.NewServer()
	a1 := NewA1Server(2)
	externalv1.RegisterExternalMatchmakingA1ServiceServer(srv, a1)
	conn := newBufconnConn(t, srv)
	client := externalv1.NewExternalMatchmakingA1ServiceClient(conn)
	ctx := testContext(t)

	// Push a pool snapshot through SyncPool and wait for the half-close
	// round-trip, so the server has provably applied it before the next
	// submission.
	syncStream, err := client.SyncPool(ctx)
	require.NoError(t, err)
	require.NoError(t, syncStream.Send(&externalv1.SyncPoolRequest{
		Pool: &externalv1.MatchPool{
			Version: 1,
			Matches: []*externalv1.MatchInfo{
				{MatchId: "m1", PartyCount: 1, Players: []*externalv1.PlayerInfo{{Id: "x1"}}},
			},
		},
	}))
	_, err = syncStream.CloseAndRecv()
	require.NoError(t, err)

	// The open snapshot match has room: the next player is seated into it.
	resp, err := client.SubmitPlayer(ctx, &externalv1.SubmitPlayerRequest{
		Player: &externalv1.PlayerInfo{Id: "p1"},
	})
	require.NoError(t, err)
	require.NotNil(t, resp.GetUpdate())
	assert.Equal(t, "m1", resp.GetUpdate().GetMatchId())
	require.Len(t, resp.GetUpdate().GetPlacements(), 1)
	assert.Equal(t, "p1", resp.GetUpdate().GetPlacements()[0].GetPlayerId())
}

// TestA2Server_SubmitPlayerWithPoolOverBufconn verifies the A2 pattern: a
// player submitted with a piggybacked pool snapshot receives a proposal that
// fills the snapshot's open match.
func TestA2Server_SubmitPlayerWithPoolOverBufconn(t *testing.T) {
	srv := grpc.NewServer()
	a2 := NewA2Server(2)
	externalv1.RegisterExternalMatchmakingA2ServiceServer(srv, a2)
	conn := newBufconnConn(t, srv)
	client := externalv1.NewExternalMatchmakingA2ServiceClient(conn)
	ctx := testContext(t)

	resp, err := client.SubmitPlayerWithPool(ctx, &externalv1.SubmitPlayerWithPoolRequest{
		Player: &externalv1.PlayerInfo{Id: "p1"},
		Pool: &externalv1.MatchPool{
			Version: 3,
			Matches: []*externalv1.MatchInfo{
				{MatchId: "m9", PartyCount: 1, Players: []*externalv1.PlayerInfo{{Id: "x1"}}},
			},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, resp.GetUpdate())
	assert.Equal(t, "m9", resp.GetUpdate().GetMatchId())
	assert.Equal(t, "p1", resp.GetUpdate().GetPlacements()[0].GetPlayerId())
}

// TestBServer_SubmitBatchOverBufconn verifies the B pattern: a batch of
// players submitted over bufconn receives one proposal per player, in
// submission order, each the instant it is decided.
func TestBServer_SubmitBatchOverBufconn(t *testing.T) {
	srv := grpc.NewServer()
	b := NewBServer(2)
	externalv1.RegisterExternalMatchmakingBServiceServer(srv, b)
	conn := newBufconnConn(t, srv)
	client := externalv1.NewExternalMatchmakingBServiceClient(conn)
	ctx := testContext(t)

	resp, err := client.SubmitBatch(ctx, &externalv1.SubmitBatchRequest{
		Players: []*externalv1.PlayerInfo{
			{Id: "p1"}, {Id: "p2"},
		},
		Pool: &externalv1.MatchPool{
			Version: 1,
			Matches: []*externalv1.MatchInfo{
				{MatchId: "m1", PartyCount: 1, Players: []*externalv1.PlayerInfo{{Id: "x1"}}},
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, resp.GetUpdates(), 2, "one proposal per submitted player")

	// p1 fills the open snapshot match; p2 opens a new match (it is full).
	assert.Equal(t, "m1", resp.GetUpdates()[0].GetMatchId())
	assert.Equal(t, "p1", resp.GetUpdates()[0].GetPlacements()[0].GetPlayerId())
	assert.NotEqual(t, "m1", resp.GetUpdates()[1].GetMatchId())
	assert.Equal(t, "p2", resp.GetUpdates()[1].GetPlacements()[0].GetPlayerId())
}

// TestCServer_SessionOverBufconn verifies the C pattern: a bidi session
// multiplexes pool updates and player submissions; each player receives its
// proposal on the same stream, and a pool update lands before the players
// submitted after it.
func TestCServer_SessionOverBufconn(t *testing.T) {
	srv := grpc.NewServer()
	c := NewCServer(3)
	externalv1.RegisterExternalMatchmakingCServiceServer(srv, c)
	conn := newBufconnConn(t, srv)
	client := externalv1.NewExternalMatchmakingCServiceClient(conn)
	ctx := testContext(t)

	stream, err := client.Session(ctx)
	require.NoError(t, err)

	// First player on an empty view: a new match is opened (uuid id — it is
	// opaque to the client).
	require.NoError(t, stream.Send(&externalv1.SessionRequest{
		Message: &externalv1.SessionRequest_Player{Player: &externalv1.PlayerInfo{Id: "p1"}},
	}))
	resp1, err := stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp1.GetUpdate())
	assert.Equal(t, "p1", resp1.GetUpdate().GetPlacements()[0].GetPlayerId())

	// Push a pool snapshot, then a second player: the server processes the
	// stream in order, so the second player is seated into the snapshot's
	// open match. The snapshot's match holds more seats than the match the
	// first player opened, so it is unambiguously the fill candidate: had
	// the snapshot been processed after the player, the player would have
	// gone into the first player's match instead.
	require.NoError(t, stream.Send(&externalv1.SessionRequest{
		Message: &externalv1.SessionRequest_Pool{Pool: &externalv1.MatchPool{
			Version: 2,
			Matches: []*externalv1.MatchInfo{
				{MatchId: "m2", PartyCount: 2, Players: []*externalv1.PlayerInfo{{Id: "x1"}, {Id: "x2"}}},
			},
		}},
	}))
	require.NoError(t, stream.Send(&externalv1.SessionRequest{
		Message: &externalv1.SessionRequest_Player{Player: &externalv1.PlayerInfo{Id: "p2"}},
	}))
	resp2, err := stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp2.GetUpdate())
	assert.Equal(t, "m2", resp2.GetUpdate().GetMatchId())
	assert.Equal(t, "p2", resp2.GetUpdate().GetPlacements()[0].GetPlayerId())

	require.NoError(t, stream.CloseSend())
}

// TestCServer_SessionPipelinedSubmissions verifies the C pattern's
// multiplexing contract: submissions pipeline on the shared session with no
// lockstep, proposals are matched to players by identity (they may arrive in
// any order), and the simulated decision latency lives in the demultiplexed
// per-player handling — concurrent slow decisions do not serialize behind
// each other.
func TestCServer_SessionPipelinedSubmissions(t *testing.T) {
	srv := grpc.NewServer()
	c := NewCServer(2, WithRespondDelay(30*time.Millisecond, 40*time.Millisecond))
	externalv1.RegisterExternalMatchmakingCServiceServer(srv, c)
	conn := newBufconnConn(t, srv)
	client := externalv1.NewExternalMatchmakingCServiceClient(conn)
	ctx := testContext(t)

	stream, err := client.Session(ctx)
	require.NoError(t, err)

	// Pipeline four submissions without waiting for any response: each one's
	// placement decision takes its own random time in the configured range.
	for _, id := range []string{"p1", "p2", "p3", "p4"} {
		require.NoError(t, stream.Send(&externalv1.SessionRequest{
			Message: &externalv1.SessionRequest_Player{Player: &externalv1.PlayerInfo{Id: id}},
		}))
	}

	// Collect the proposals in arrival order and match them by player
	// identity: concurrent decisions may come back in any order.
	byID := make(map[string]*externalv1.SessionResponse)
	start := time.Now()
	for i := 0; i < 4; i++ {
		resp, err := stream.Recv()
		require.NoError(t, err)
		require.Len(t, resp.GetUpdate().GetPlacements(), 1)
		byID[resp.GetUpdate().GetPlacements()[0].GetPlayerId()] = resp
	}
	elapsed := time.Since(start)

	for _, id := range []string{"p1", "p2", "p3", "p4"} {
		resp, ok := byID[id]
		require.True(t, ok, "player %s must receive a proposal", id)
		assert.Equal(t, id, resp.GetUpdate().GetPlacements()[0].GetPlayerId())
	}

	// The four delayed decisions run concurrently inside their demultiplexed
	// handlers: the session answers them in about one service delay, not four
	// serialized ones (under the old sequential loop this would take
	// 120-160ms; 90ms separates the two regimes with margin).
	assert.Less(t, elapsed, 90*time.Millisecond,
		"pipelined submissions must not serialize behind the decision latency")

	require.NoError(t, stream.CloseSend())
}

// TestServer_RespondDelay verifies the WithRespondDelay option: a configured
// range holds each response for at least the lower bound, an absent option
// keeps responses prompt, and for B one delay covers the whole batch.
func TestServer_RespondDelay(t *testing.T) {
	t.Run("A2 holds the response for at least the delay lower bound", func(t *testing.T) {
		srv := grpc.NewServer()
		a2 := NewA2Server(2, WithRespondDelay(30*time.Millisecond, 40*time.Millisecond))
		externalv1.RegisterExternalMatchmakingA2ServiceServer(srv, a2)
		conn := newBufconnConn(t, srv)
		client := externalv1.NewExternalMatchmakingA2ServiceClient(conn)
		ctx := testContext(t)

		start := time.Now()
		resp, err := client.SubmitPlayerWithPool(ctx, &externalv1.SubmitPlayerWithPoolRequest{
			Player: &externalv1.PlayerInfo{Id: "p1"},
		})
		require.NoError(t, err)
		require.NotNil(t, resp.GetUpdate())
		assert.GreaterOrEqual(t, time.Since(start), 30*time.Millisecond,
			"response must not precede the delay lower bound")
	})

	t.Run("A2 without the option responds promptly", func(t *testing.T) {
		srv := grpc.NewServer()
		a2 := NewA2Server(2)
		externalv1.RegisterExternalMatchmakingA2ServiceServer(srv, a2)
		conn := newBufconnConn(t, srv)
		client := externalv1.NewExternalMatchmakingA2ServiceClient(conn)
		ctx := testContext(t)

		start := time.Now()
		resp, err := client.SubmitPlayerWithPool(ctx, &externalv1.SubmitPlayerWithPoolRequest{
			Player: &externalv1.PlayerInfo{Id: "p1"},
		})
		require.NoError(t, err)
		require.NotNil(t, resp.GetUpdate())
		assert.Less(t, time.Since(start), 30*time.Millisecond,
			"no delay configured")
	})

	t.Run("B delays once per batch", func(t *testing.T) {
		srv := grpc.NewServer()
		b := NewBServer(2, WithRespondDelay(30*time.Millisecond, 40*time.Millisecond))
		externalv1.RegisterExternalMatchmakingBServiceServer(srv, b)
		conn := newBufconnConn(t, srv)
		client := externalv1.NewExternalMatchmakingBServiceClient(conn)
		ctx := testContext(t)

		start := time.Now()
		resp, err := client.SubmitBatch(ctx, &externalv1.SubmitBatchRequest{
			Players: []*externalv1.PlayerInfo{{Id: "p1"}, {Id: "p2"}},
		})
		require.NoError(t, err)
		require.Len(t, resp.GetUpdates(), 2, "one proposal per submitted player")
		assert.GreaterOrEqual(t, time.Since(start), 30*time.Millisecond,
			"the single batch delay applies to every player in the batch")
	})
}
