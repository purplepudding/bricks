package test

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/lib/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func TestIntegration_RequestMatch_CanSuccessfullyMatch(t *testing.T) {
	req := &matchmaking.RequestMatchRequest{}

	cc, err := grpc.NewClient("localhost:8080", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() {
		_ = cc.Close()
	}()

	cli := matchmaking.NewMatchmakingServiceClient(cc)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Create first player to match
	go func() {
		_, err := cli.RequestMatch(ctx, req)
		assert.NoError(t, err)
	}()

	// Create second player to match
	resp, err := cli.RequestMatch(ctx, req)
	assert.NoError(t, err)

	msg, err := resp.Recv()
	assert.NoError(t, err)

	test.ProtoEq(t, &matchmaking.RequestMatchResponse{ // AwaitingMatch response
		Update: &matchmaking.RequestMatchResponse_AwaitingMatch{
			AwaitingMatch: &matchmaking.AwaitingMatch{},
		},
	}, msg)

	msg, err = resp.Recv()
	assert.NoError(t, err)

	test.ProtoEq(t, &matchmaking.RequestMatchResponse{ // MatchFound response
		Update: &matchmaking.RequestMatchResponse_MatchFound{
			MatchFound: &matchmaking.MatchFound{},
		},
	}, msg)

	msg, err = resp.Recv()
	assert.ErrorIs(t, err, io.EOF)
}

func TestIntegration_RequestMatch_ErrorHandling(t *testing.T) {
	tests := []struct {
		name string
		req  *matchmaking.RequestMatchRequest
		code codes.Code
	}{
		{
			name: "invalid port",
			req:  &matchmaking.RequestMatchRequest{Port: -1},
			code: codes.InvalidArgument,
		},
		{
			name: "timeout scenario",
			req:  &matchmaking.RequestMatchRequest{},
			code: codes.DeadlineExceeded,
		},
		{
			name: "expired context",
			req:  &matchmaking.RequestMatchRequest{},
			code: codes.Canceled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc, err := grpc.NewClient("localhost:8080", grpc.WithTransportCredentials(insecure.NewCredentials()))
			require.NoError(t, err)
			defer func() {
				_ = cc.Close()
			}()

			cli := matchmaking.NewMatchmakingServiceClient(cc)

			ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond*10)
			defer cancel()

			_, err = cli.RequestMatch(ctx, tt.req)

			if tt.code != codes.OK {
				assert.Error(t, err)
				s, _ := status.FromError(err)
				assert.Equal(t, tt.code, s.Code())
			}
		})
	}
}

func TestIntegration_RequestMatch_InputValidation(t *testing.T) {
	// Test duplicate player registration
	t.Run("duplicate player ID", func(t *testing.T) {
		cc, err := grpc.NewClient("localhost:8080", grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		defer func() {
			_ = cc.Close()
		}()

		cli := matchmaking.NewMatchmakingServiceClient(cc)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// First registration
		_, err = cli.RequestMatch(ctx, &matchmaking.RequestMatchRequest{Port: 1234})
		assert.NoError(t, err)

		// Second registration with same port
		_, err = cli.RequestMatch(ctx, &matchmaking.RequestMatchRequest{Port: 1234})
		assert.Error(t, err)
		s, _ := status.FromError(err)
		assert.Equal(t, codes.InvalidArgument, s.Code())
	})

	// Test malformed request payload
	t.Run("malformed request", func(t *testing.T) {
		cc, err := grpc.NewClient("localhost:8080", grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		defer func() {
			_ = cc.Close()
		}()

		cli := matchmaking.NewMatchmakingServiceClient(cc)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, err = cli.RequestMatch(ctx, nil)
		assert.Error(t, err)
		s, _ := status.FromError(err)
		assert.Equal(t, codes.InvalidArgument, s.Code())
	})
}

func TestIntegration_RequestMatch_Concurrency(t *testing.T) {
	// Test concurrent match requests
	const numRequests = 10
	var wg sync.WaitGroup
	var matches int

	t.Run("concurrent requests", func(t *testing.T) {
		cc, err := grpc.NewClient("localhost:8080", grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		defer func() {
			_ = cc.Close()
		}()

		cli := matchmaking.NewMatchmakingServiceClient(cc)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		wg.Add(numRequests)
		for i := 0; i < numRequests; i++ {
			go func() {
				defer wg.Done()
				_, err := cli.RequestMatch(ctx, &matchmaking.RequestMatchRequest{Port: int32(i)})
				assert.NoError(t, err)
			}()
		}

		wg.Wait()
		assert.Equal(t, numRequests, matches)
	})
}

func TestIntegration_RequestMatch_ChannelClosure(t *testing.T) {
	t.Run("context cancellation", func(t *testing.T) {
		cc, err := grpc.NewClient("localhost:8080", grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		defer func() {
			_ = cc.Close()
		}()

		cli := matchmaking.NewMatchmakingServiceClient(cc)

		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond*10)
		defer cancel()

		// Cancel context during request
		cancel()
		_, err = cli.RequestMatch(ctx, &matchmaking.RequestMatchRequest{})
		assert.Error(t, err)
		s, _ := status.FromError(err)
		assert.Equal(t, codes.Canceled, s.Code())
	})
}
