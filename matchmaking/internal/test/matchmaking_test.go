package test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/lib/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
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

func newMatchmakingClient(t *testing.T) matchmaking.MatchmakingServiceClient {
	cc, err := grpc.NewClient("localhost:8080", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = cc.Close()
	})
	return matchmaking.NewMatchmakingServiceClient(cc)
}

// TestIntegration_RequestMatch_EnrollAwaitAndReceive verifies the enrollment flow:
// the player is enqueued onto the queue, receives AwaitingMatch, then its match
// result is delivered over the per-player subscription and the stream closes.
func TestIntegration_RequestMatch_EnrollAwaitAndReceive(t *testing.T) {
	cli := newMatchmakingClient(t)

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

// TestIntegration_RequestMatch_PlayerIDValidation verifies that requests without
// a valid player identity in JWT metadata are rejected with InvalidArgument.
func TestIntegration_RequestMatch_PlayerIDValidation(t *testing.T) {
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
			cli := newMatchmakingClient(t)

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
// can enroll concurrently without interfering with each other.
func TestIntegration_RequestMatch_ConcurrentEnrollment(t *testing.T) {
	const numPlayers = 10

	cli := newMatchmakingClient(t)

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
			// Drain the stream: AwaitingMatch, MatchFound, then EOF.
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
