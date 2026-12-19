package benchmark_test

import (
	"context"
	"net"
	"testing"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/benchmark"
	"github.com/purplepudding/bricks/matchmaking/internal/external"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

const (
	smokePlayers     = 8
	smokeMatchSize   = 2
	smokeArrival     = time.Millisecond
	smokeConcurrency = 4
	smokeRunTimeout  = 10 * time.Second
)

// newBufconnConn serves srv over an in-process bufconn listener and returns
// a client connection dialed into it.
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

func smokeConfig() benchmark.Config {
	return benchmark.Config{
		Players:     smokePlayers,
		Arrival:     smokeArrival,
		MatchSize:   smokeMatchSize,
		Concurrency: smokeConcurrency,
		BatchSize:   4,
		MaxWait:     5 * time.Millisecond,
		RunTimeout:  smokeRunTimeout,
	}
}

// TestHarness_AllPatternsPublishMatches is the smoke run (task 4.1): the
// load generator drives the real worker (dispatcher + guardrail) against
// each reference implementation over bufconn, and every submitted player
// receives a published match for all four patterns.
func TestHarness_AllPatternsPublishMatches(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t.Run("A1", func(t *testing.T) {
		srv := grpc.NewServer()
		a1 := external.NewA1Server(smokeMatchSize)
		externalv1.RegisterExternalMatchmakingA1ServiceServer(srv, a1)
		conn := newBufconnConn(t, srv)

		decider, err := benchmark.NewA1Decider(ctx, externalv1.NewExternalMatchmakingA1ServiceClient(conn))
		require.NoError(t, err)

		result, err := benchmark.Run(ctx, smokeConfig(), decider, decider)
		require.NoError(t, err)
		assert.Equal(t, smokePlayers, result.Matched, "all players must be matched")
		assert.Greater(t, result.LatencyP50, time.Duration(0))
	})

	t.Run("A2", func(t *testing.T) {
		srv := grpc.NewServer()
		a2 := external.NewA2Server(smokeMatchSize)
		externalv1.RegisterExternalMatchmakingA2ServiceServer(srv, a2)
		conn := newBufconnConn(t, srv)

		decider := benchmark.NewA2Decider(externalv1.NewExternalMatchmakingA2ServiceClient(conn))

		result, err := benchmark.Run(ctx, smokeConfig(), decider, decider)
		require.NoError(t, err)
		assert.Equal(t, smokePlayers, result.Matched, "all players must be matched")
		assert.Greater(t, result.LatencyP50, time.Duration(0))
	})

	t.Run("B", func(t *testing.T) {
		srv := grpc.NewServer()
		b := external.NewBServer(smokeMatchSize)
		externalv1.RegisterExternalMatchmakingBServiceServer(srv, b)
		conn := newBufconnConn(t, srv)

		decider := benchmark.NewBDecider(externalv1.NewExternalMatchmakingBServiceClient(conn), 4, 5*time.Millisecond)

		result, err := benchmark.Run(ctx, smokeConfig(), decider, decider)
		require.NoError(t, err)
		assert.Equal(t, smokePlayers, result.Matched, "all players must be matched")
		assert.Greater(t, result.LatencyP50, time.Duration(0))
	})

	t.Run("C", func(t *testing.T) {
		srv := grpc.NewServer()
		c := external.NewCServer(smokeMatchSize)
		externalv1.RegisterExternalMatchmakingCServiceServer(srv, c)
		conn := newBufconnConn(t, srv)

		decider, err := benchmark.NewCDecider(ctx, externalv1.NewExternalMatchmakingCServiceClient(conn))
		require.NoError(t, err)

		result, err := benchmark.Run(ctx, smokeConfig(), decider, decider)
		require.NoError(t, err)
		assert.Equal(t, smokePlayers, result.Matched, "all players must be matched")
		assert.Greater(t, result.LatencyP50, time.Duration(0))
	})
}
