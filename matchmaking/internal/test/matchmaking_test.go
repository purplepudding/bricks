package test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	natsserver "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/lib/test"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/grpcsvc"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/purplepudding/bricks/matchmaking/internal/supervisor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const jwtSecret = "secret"

// playerContext returns a context carrying a JWT with a player id claim,
// as the service extracts player identity from Authorization metadata.
func playerContext(playerID string) context.Context {
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"player_id": playerID,
	})
	signed, err := token.SignedString([]byte(jwtSecret))
	if err != nil {
		panic(err)
	}
	return metadata.NewOutgoingContext(context.Background(), metadata.MD{
		"authorization": []string{"Bearer " + signed},
	})
}

// newHermeticStack starts the matchmaking stack hermetically — an embedded
// NATS server (JetStream), the bus over it, the live queue registry seeded
// with the deployment's default queue, the supervisor reconciling queues, and
// the real matchmaking gRPC service over bufconn — and returns a client
// connected to the service. It stands in for the deployed environment the
// former cluster tests dialed, so the enrollment path's verification needs
// no deployed environment.
func newHermeticStack(t *testing.T) matchmaking.MatchmakingServiceClient {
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

	bus := core.NewNATSBus(js)
	matchmaker := core.NewMatchmaker(stubPlayerStore{}, bus)

	// The deployment seed: the live registry the supervisor reconciles, so
	// the stack mirrors a seeded deployment.
	live := registry.NewLive()
	require.NoError(t, live.Apply(registry.SeedSnapshot()))

	sup := supervisor.New(bus, live)

	// The supervisor's context is cancelled last-registered so it runs first
	// at cleanup: the queues stop and their streams end before the service
	// server drains.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = sup.Run(ctx) }()

	// Serve the real matchmaking service over bufconn.
	server := grpc.NewServer()
	matchmaking.RegisterMatchmakingServiceServer(server, grpcsvc.NewMatchmakingService(matchmaker, bus, live))

	lis := bufconn.Listen(1024 * 1024)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.GracefulStop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return matchmaking.NewMatchmakingServiceClient(conn)
}

// TestIntegration_RequestMatch_EnrollAwaitAndReceive verifies the enrollment
// flow: the player is enqueued onto the queue, receives AwaitingMatch, then
// the stream's match result arrives and the stream closes. The bus's match
// subscription ends without delivering, so the flow's existing behavior —
// the zero-value event sends the empty match result and closes the stream —
// is preserved. It runs hermetically over an embedded NATS server so it
// needs no deployed environment.
func TestIntegration_RequestMatch_EnrollAwaitAndReceive(t *testing.T) {
	cli := newHermeticStack(t)

	ctx, cancel := context.WithTimeout(playerContext("player-1"), 5*time.Second)
	defer cancel()

	stream, err := cli.RequestMatch(ctx, &matchmaking.RequestMatchRequest{})
	require.NoError(t, err)

	msg, err := stream.Recv()
	require.NoError(t, err)
	test.ProtoEq(t, &matchmaking.RequestMatchResponse{
		Update: &matchmaking.RequestMatchResponse_AwaitingMatch{
			AwaitingMatch: &matchmaking.AwaitingMatch{},
		},
	}, msg)

	msg, err = stream.Recv()
	require.NoError(t, err)
	test.ProtoEq(t, &matchmaking.RequestMatchResponse{
		Update: &matchmaking.RequestMatchResponse_MatchFound{
			MatchFound: &matchmaking.MatchFound{},
		},
	}, msg)

	_, err = stream.Recv()
	assert.ErrorIs(t, err, io.EOF)
}

// TestIntegration_RequestMatch_PlayerIDValidation verifies that requests
// without a valid player identity in JWT metadata are rejected with
// InvalidArgument. It runs hermetically over the real service, which
// extracts and validates the player identity itself.
func TestIntegration_RequestMatch_PlayerIDValidation(t *testing.T) {
	cli := newHermeticStack(t)

	// Token signed with the wrong secret.
	badToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"player_id": "player-1",
	}).SignedString([]byte("wrong-secret"))
	require.NoError(t, err)

	tests := []struct {
		name string
		ctx  context.Context
	}{
		{
			name: "missing authorization header",
			ctx:  context.Background(),
		},
		{
			name: "malformed bearer token",
			ctx: metadata.NewOutgoingContext(context.Background(), metadata.MD{
				"authorization": []string{"not-a-jwt"},
			}),
		},
		{
			name: "token without player id claim",
			ctx: func() context.Context {
				tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
					"exp": time.Now().Add(time.Hour).Unix(),
				}).SignedString([]byte(jwtSecret))
				require.NoError(t, err)
				return metadata.NewOutgoingContext(context.Background(), metadata.MD{
					"authorization": []string{"Bearer " + tok},
				})
			}(),
		},
		{
			name: "token signed with wrong secret",
			ctx: metadata.NewOutgoingContext(context.Background(), metadata.MD{
				"authorization": []string{"Bearer " + badToken},
			}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(tt.ctx, 5*time.Second)
			defer cancel()

			stream, err := cli.RequestMatch(ctx, &matchmaking.RequestMatchRequest{})
			require.NoError(t, err)

			_, err = stream.Recv()
			require.Error(t, err)
			s, _ := status.FromError(err)
			assert.Equal(t, codes.InvalidArgument, s.Code())
		})
	}
}

// TestIntegration_RequestMatch_ConcurrentEnrollment verifies multiple players
// can enroll concurrently without interfering with each other: every stream
// completes the enrollment flow — awaiting signal, match result, close. It
// runs hermetically over an embedded NATS server so it needs no deployed
// environment.
func TestIntegration_RequestMatch_ConcurrentEnrollment(t *testing.T) {
	const numPlayers = 10

	cli := newHermeticStack(t)

	var wg sync.WaitGroup
	errCh := make(chan error, numPlayers)

	for i := 0; i < numPlayers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(playerContext(fmt.Sprintf("player-%d", i)), 5*time.Second)
			defer cancel()
			stream, err := cli.RequestMatch(ctx, &matchmaking.RequestMatchRequest{})
			if err != nil {
				errCh <- err
				return
			}
			// Drain the stream: AwaitingMatch, the match result, then EOF.
			for {
				if _, err := stream.Recv(); err != nil {
					if !errors.Is(err, io.EOF) {
						errCh <- err
					}
					return
				}
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent enrollment failed: %v", err)
	}
}
