package allocator

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	allocatorv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/allocator"
	"github.com/purplepudding/bricks/lib/clients/grpccli"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/external"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

// newBufconnConn serves srv over an in-process bufconn listener with the
// production dial options (grpccli) and returns a client connection dialed
// into it. The server is stopped and the connection closed when the test
// ends.
func newBufconnConn(t *testing.T, srv *grpc.Server) *grpc.ClientConn {
	t.Helper()

	lis := bufconn.Listen(1024 * 1024)

	go func() {
		_ = srv.Serve(lis)
	}()

	conn, err := grpc.NewClient("passthrough:///bufnet",
		append(grpccli.DialOpts(),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return lis.DialContext(ctx)
			}))...)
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

// TestExternalAllocator_AllocateServerOverBufconn verifies the shipped
// client path end to end: the seam converts the match into the contract's
// request (identity + seated players), the reference allocator answers over
// bufconn, and the response's echoed key and server endpoint come back as
// the core server the worker attaches to the match.
func TestExternalAllocator_AllocateServerOverBufconn(t *testing.T) {
	srv := grpc.NewServer()
	alloc := external.NewReferenceAllocator(
		allocatorv1.Server{Name: "server-a", Address: "10.0.0.1:7777"},
		allocatorv1.Server{Name: "server-b", Address: "10.0.0.2:7777"},
	)
	allocatorv1.RegisterServerAllocatorServiceServer(srv, alloc)

	allocator := NewAllocatorFromConn(newBufconnConn(t, srv))
	ctx := testContext(t)

	match := core.Match{
		MatchId: "match-1",
		Teams: []core.TeamSeats{{Players: []core.Player{
			{ID: "p1", Address: "10.1.1.1:0", Latency: 12, Region: "eu", CreatedAt: time.Now()},
			{ID: "p2", Region: "eu", CreatedAt: time.Now()},
		}}},
	}

	server, err := allocator.AllocateServer(ctx, match)
	require.NoError(t, err)
	assert.Equal(t, "server-a", server.Name)
	assert.Equal(t, "10.0.0.1:7777", server.Address)

	// A repeat request for the same match comes back with the already
	// allocated server: the contract's idempotency obligation holds on the
	// shipped client path too.
	again, err := allocator.AllocateServer(ctx, match)
	require.NoError(t, err)
	assert.Equal(t, server.Name, again.Name)
	assert.Equal(t, server.Address, again.Address)
}

// recordingAllocator is a test double for the external allocator service
// that records every allocation request it receives and answers each with a
// fixed server: tests assert the request's payload (the seated players'
// enrollment blobs) without the reference allocator's pool behavior.
type recordingAllocator struct {
	allocatorv1.UnimplementedServerAllocatorServiceServer

	mu       sync.Mutex
	requests []*allocatorv1.AllocateServerRequest
}

func (a *recordingAllocator) AllocateServer(_ context.Context, req *allocatorv1.AllocateServerRequest) (*allocatorv1.AllocateServerResponse, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	a.mu.Unlock()
	return &allocatorv1.AllocateServerResponse{
		MatchId: req.GetMatchId(),
		Server:  &allocatorv1.Server{Name: "server-a", Address: "10.0.0.1:7777"},
	}, nil
}

func (a *recordingAllocator) RecordedRequests() []*allocatorv1.AllocateServerRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]*allocatorv1.AllocateServerRequest(nil), a.requests...)
}

// TestExternalAllocator_SeatedPlayersCarryExternalData verifies the
// enrollment blob rides the allocation request: each seated player's
// PlayerInfo carries the opaque external data supplied at enrollment,
// untouched (design D9 — allocators use whatever the player's client
// supplied).
func TestExternalAllocator_SeatedPlayersCarryExternalData(t *testing.T) {
	srv := grpc.NewServer()
	rec := &recordingAllocator{}
	allocatorv1.RegisterServerAllocatorServiceServer(srv, rec)

	allocator := NewAllocatorFromConn(newBufconnConn(t, srv))
	ctx := testContext(t)

	gold := []byte(`{"tier":"gold"}`)
	silver := []byte(`{"tier":"silver"}`)
	match := core.Match{
		MatchId: "match-blob",
		Teams: []core.TeamSeats{{Players: []core.Player{
			{ID: "p1", Address: "10.1.1.1:0", ExternalData: gold},
			{ID: "p2", ExternalData: silver},
		}}},
	}

	server, err := allocator.AllocateServer(ctx, match)
	require.NoError(t, err)
	assert.Equal(t, "server-a", server.Name)

	requests := rec.RecordedRequests()
	require.Len(t, requests, 1, "exactly one allocation request was issued")
	req := requests[0]
	assert.Equal(t, "match-blob", req.GetMatchId())
	require.Len(t, req.GetPlayers(), 2)
	assert.Equal(t, gold, req.GetPlayers()[0].GetExternalData(),
		"p1's enrollment blob rides the request untouched")
	assert.Equal(t, silver, req.GetPlayers()[1].GetExternalData(),
		"p2's enrollment blob rides the request untouched")
}

// TestExternalAllocator_EmptyPoolErrors verifies an allocator with no
// endpoints configured surfaces its Internal error through the seam (the
// worker's retry path counts it as a call failure).
func TestExternalAllocator_EmptyPoolErrors(t *testing.T) {
	srv := grpc.NewServer()
	allocatorv1.RegisterServerAllocatorServiceServer(srv, external.NewReferenceAllocator())

	allocator := NewAllocatorFromConn(newBufconnConn(t, srv))
	ctx := testContext(t)

	_, err := allocator.AllocateServer(ctx, core.Match{MatchId: "match-1"})
	require.Error(t, err)
}

// TestNewAllocatorEmptyAddressErrors verifies the seam has no local strategy:
// an empty allocator address is a configuration error, not a degraded mode —
// the allocator worker exits without starting in that case (design D6).
func TestNewAllocatorEmptyAddressErrors(t *testing.T) {
	_, err := NewAllocator("")
	require.Error(t, err)
}

// TestNewAllocatorDialsConfiguredAddress verifies a configured address dials
// (the connection is lazy, so the dial succeeds against an unreachable
// address without blocking) — the shipped constructor path used by the
// allocator worker binary.
func TestNewAllocatorDialsConfiguredAddress(t *testing.T) {
	allocator, err := NewAllocator("127.0.0.1:0")
	require.NoError(t, err, "dialing a configured address must not fail")
	require.NotNil(t, allocator)
}
