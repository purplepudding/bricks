package external

import (
	"testing"

	allocatorv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/allocator"
	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestReferenceAllocator_AllocateServerOverBufconn verifies the reference
// allocator on the wire: a request carries the match identity and seated
// players and the response echoes the match with its allocated endpoint.
func TestReferenceAllocator_AllocateServerOverBufconn(t *testing.T) {
	srv := grpc.NewServer()
	alloc := NewReferenceAllocator(
		allocatorv1.Server{Name: "server-a", Address: "10.0.0.1:7777"},
		allocatorv1.Server{Name: "server-b", Address: "10.0.0.2:7777"},
	)
	allocatorv1.RegisterServerAllocatorServiceServer(srv, alloc)
	conn := newBufconnConn(t, srv)
	client := allocatorv1.NewServerAllocatorServiceClient(conn)
	ctx := testContext(t)

	resp, err := client.AllocateServer(ctx, &allocatorv1.AllocateServerRequest{
		MatchId: "match-1",
		Players: []*externalv1.PlayerInfo{{Id: "p1"}, {Id: "p2"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "match-1", resp.GetMatchId(), "the response echoes the allocation key")
	require.NotNil(t, resp.GetServer())
	assert.Equal(t, "server-a", resp.GetServer().GetName())
	assert.Equal(t, "10.0.0.1:7777", resp.GetServer().GetAddress())
}

// TestReferenceAllocator_IdempotentAllocation verifies the contract's
// idempotency obligation on the wire: a repeated request for the same match
// returns the already-allocated server rather than allocating a second one.
func TestReferenceAllocator_IdempotentAllocation(t *testing.T) {
	srv := grpc.NewServer()
	alloc := NewReferenceAllocator(
		allocatorv1.Server{Name: "server-a", Address: "10.0.0.1:7777"},
		allocatorv1.Server{Name: "server-b", Address: "10.0.0.2:7777"},
	)
	allocatorv1.RegisterServerAllocatorServiceServer(srv, alloc)
	conn := newBufconnConn(t, srv)
	client := allocatorv1.NewServerAllocatorServiceClient(conn)
	ctx := testContext(t)

	req := &allocatorv1.AllocateServerRequest{MatchId: "match-1"}
	first, err := client.AllocateServer(ctx, req)
	require.NoError(t, err)

	// A repeat (queue redelivery, retry after failure, worker restart) must
	// come back with the same endpoint.
	second, err := client.AllocateServer(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, first.GetServer().GetName(), second.GetServer().GetName())
	assert.Equal(t, first.GetServer().GetAddress(), second.GetServer().GetAddress())

	// A different match still gets an endpoint (round-robin, not the same
	// server while the pool has room).
	other, err := client.AllocateServer(ctx, &allocatorv1.AllocateServerRequest{MatchId: "match-2"})
	require.NoError(t, err)
	assert.NotEqual(t, first.GetServer().GetName(), other.GetServer().GetName())
}

// TestReferenceAllocator_EmptyPoolErrors verifies an allocator with no
// endpoints configured reports an Internal error rather than hanging or
// allocating a zero-value server.
func TestReferenceAllocator_EmptyPoolErrors(t *testing.T) {
	srv := grpc.NewServer()
	allocatorv1.RegisterServerAllocatorServiceServer(srv, NewReferenceAllocator())
	conn := newBufconnConn(t, srv)
	client := allocatorv1.NewServerAllocatorServiceClient(conn)
	ctx := testContext(t)

	_, err := client.AllocateServer(ctx, &allocatorv1.AllocateServerRequest{MatchId: "match-1"})
	require.Error(t, err)
	s, _ := status.FromError(err)
	assert.Equal(t, codes.Internal, s.Code())
}
