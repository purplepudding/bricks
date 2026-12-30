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

// TestA1Server_SubmitPlayerOverBufconn verifies the synced-pool pattern (the
// wire shape the spike benchmark recorded as A1): a player submitted over
// bufconn receives a ProposedMatchUpdate, and a pool snapshot pushed through
// SyncPool becomes the fill target for the next submission.
func TestA1Server_SubmitPlayerOverBufconn(t *testing.T) {
	srv := grpc.NewServer()
	a1 := NewA1Server(2)
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(srv, a1)
	conn := newBufconnConn(t, srv)
	client := externalv1.NewExternalMatchmakingSyncedPoolServiceClient(conn)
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

// TestServer_RespondDelay verifies the WithRespondDelay option: a configured
// range holds each decision response for at least the lower bound, and an
// absent option keeps responses prompt. Only submission responses are
// delayed; the sync stream is a push/apply path with nothing to slow down.
func TestServer_RespondDelay(t *testing.T) {
	t.Run("A1 holds the response for at least the delay lower bound", func(t *testing.T) {
		srv := grpc.NewServer()
		a1 := NewA1Server(2, WithRespondDelay(30*time.Millisecond, 40*time.Millisecond))
		externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(srv, a1)
		conn := newBufconnConn(t, srv)
		client := externalv1.NewExternalMatchmakingSyncedPoolServiceClient(conn)
		ctx := testContext(t)

		start := time.Now()
		resp, err := client.SubmitPlayer(ctx, &externalv1.SubmitPlayerRequest{
			Player: &externalv1.PlayerInfo{Id: "p1"},
		})
		require.NoError(t, err)
		require.NotNil(t, resp.GetUpdate())
		assert.GreaterOrEqual(t, time.Since(start), 30*time.Millisecond,
			"response must not precede the delay lower bound")
	})

	t.Run("A1 without the option responds promptly", func(t *testing.T) {
		srv := grpc.NewServer()
		a1 := NewA1Server(2)
		externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(srv, a1)
		conn := newBufconnConn(t, srv)
		client := externalv1.NewExternalMatchmakingSyncedPoolServiceClient(conn)
		ctx := testContext(t)

		start := time.Now()
		resp, err := client.SubmitPlayer(ctx, &externalv1.SubmitPlayerRequest{
			Player: &externalv1.PlayerInfo{Id: "p1"},
		})
		require.NoError(t, err)
		require.NotNil(t, resp.GetUpdate())
		assert.Less(t, time.Since(start), 30*time.Millisecond,
			"no delay configured")
	})
}
