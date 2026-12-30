package external

import (
	"context"
	"io"
	"math/rand/v2"
	"sync"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// poolTracker keeps the latest pool snapshot received through a sync channel.
// Versions are monotonic; older or equal snapshots are ignored. The tracker
// backs the reference server, whose pool view arrives over a stream rather
// than with each request.
type poolTracker struct {
	mu      sync.Mutex
	pool    *externalv1.MatchPool
	version uint64
}

// apply records the snapshot when it is newer than the one held.
func (t *poolTracker) apply(pool *externalv1.MatchPool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if pool.GetVersion() > t.version {
		t.pool = pool
		t.version = pool.GetVersion()
	}
}

// snapshot returns the latest received snapshot (nil until the first one).
func (t *poolTracker) snapshot() *externalv1.MatchPool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pool
}

// ServerOption customizes a reference server for benchmark scenarios.
type ServerOption func(*serverOptions)

// serverOptions carries the benchmark-scenario knobs shared by the
// reference servers.
type serverOptions struct {
	delayMin time.Duration
	delayMax time.Duration
}

// WithRespondDelay makes every decision wait a uniformly random duration in
// [min, max] before responding, simulating a slow external service. The
// delay is disabled unless max is positive; a degenerate range (max <= min)
// yields a fixed min delay.
func WithRespondDelay(min, max time.Duration) ServerOption {
	return func(o *serverOptions) {
		o.delayMin, o.delayMax = min, max
	}
}

// resolveServerOptions folds opts into a serverOptions value.
func resolveServerOptions(opts []ServerOption) serverOptions {
	var o serverOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// wait sleeps out the configured response delay, if any. Only submission
// responses are delayed: the pool sync channels are push/apply paths with
// no per-message response to slow down.
func (o serverOptions) wait() {
	if o.delayMax <= 0 {
		return
	}
	span := int64(o.delayMax - o.delayMin)
	if span <= 0 {
		time.Sleep(o.delayMin)
		return
	}
	time.Sleep(o.delayMin + time.Duration(rand.Int64N(span+1)))
}

// A1Server is the reference implementation of the external matchmaking
// contract (the wire shape the benchmark selected as A1): a unary
// SubmitPlayer per player plus a client-streaming SyncPool through which
// Bricks pushes pool updates immediately on acceptance. The server decides
// each player against the pool it last saw and returns the proposal the
// instant the decision is made — it never batches and never waits on pool
// synchronization; the pool view may be stale and Bricks validates the
// proposal.
type A1Server struct {
	externalv1.UnimplementedExternalMatchmakingSyncedPoolServiceServer
	core *PoolMatchmaker
	pool poolTracker
	opts serverOptions
}

// NewA1Server creates an A1 reference server with a decision core sized to
// matchSize.
func NewA1Server(matchSize int, opts ...ServerOption) *A1Server {
	return &A1Server{core: NewPoolMatchmaker(matchSize), opts: resolveServerOptions(opts)}
}

// SubmitPlayer decides the submitted player against the last-synced pool
// snapshot and returns the proposal immediately.
func (s *A1Server) SubmitPlayer(_ context.Context, req *externalv1.SubmitPlayerRequest) (*externalv1.SubmitPlayerResponse, error) {
	s.opts.wait() // external-service response latency, if configured
	update, err := s.core.Decide(req.GetPlayer(), s.pool.snapshot())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &externalv1.SubmitPlayerResponse{Update: update}, nil
}

// SyncPool receives the pool snapshots Bricks propagates on acceptance and
// keeps the newest one (monotonic versions; gaps mean missed updates, which
// the next snapshot heals).
func (s *A1Server) SyncPool(stream grpc.ClientStreamingServer[externalv1.SyncPoolRequest, externalv1.SyncPoolResponse]) error {
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			return stream.SendAndClose(&externalv1.SyncPoolResponse{})
		}
		if err != nil {
			return err
		}
		s.pool.apply(req.GetPool())
	}
}
