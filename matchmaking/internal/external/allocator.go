package external

import (
	"context"
	"sync"

	allocatorv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/allocator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ReferenceAllocator is the reference implementation of the external server
// allocation contract, for use by tests: it hands each match a server
// endpoint from a fixed pool, round-robin, and honours the contract's
// idempotency obligation — a repeated allocation request for the same match
// returns the already-allocated server rather than allocating a second one.
//
// Placement policy is deliberately trivial: which server serves a match is
// entirely the external service's concern; Bricks only requests an endpoint.
type ReferenceAllocator struct {
	allocatorv1.UnimplementedServerAllocatorServiceServer

	mu        sync.Mutex
	allocated map[string]*allocatorv1.Server // match id -> server already allocated
	pool      []allocatorv1.Server           // endpoints handed out in order
	next      int                            // index of the next endpoint to hand out
}

// NewReferenceAllocator creates a reference allocator that hands out the
// given server endpoints round-robin.
func NewReferenceAllocator(servers ...allocatorv1.Server) *ReferenceAllocator {
	return &ReferenceAllocator{
		allocated: make(map[string]*allocatorv1.Server),
		pool:      servers,
	}
}

// AllocateServer allocates a server for the match. A match that was already
// allocated gets its existing server back (the idempotency obligation: queue
// delivery is at least once, so repeats must not allocate a second server).
// An empty pool is an Internal error — there is nothing to allocate. The
// seated players are read-only input; the reference policy does not consult
// them.
func (a *ReferenceAllocator) AllocateServer(_ context.Context, req *allocatorv1.AllocateServerRequest) (*allocatorv1.AllocateServerResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	matchID := req.GetMatchId()
	if srv, ok := a.allocated[matchID]; ok {
		// Idempotent repeat: return the already-allocated server.
		return &allocatorv1.AllocateServerResponse{
			MatchId: matchID,
			Server:  srv,
		}, nil
	}
	if len(a.pool) == 0 {
		return nil, status.Error(codes.Internal, "reference allocator has no server endpoints configured")
	}
	srv := a.pool[a.next%len(a.pool)]
	a.next++
	allocated := &srv
	a.allocated[matchID] = allocated
	return &allocatorv1.AllocateServerResponse{
		MatchId: matchID,
		Server:  allocated,
	}, nil
}
