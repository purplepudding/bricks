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
// is shared by the A1 and C reference servers, the two shapes whose pool
// views arrive over a stream rather than with each request.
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

// A1Server is the reference implementation of candidate shape A1: a unary
// SubmitPlayer per player plus a client-streaming SyncPool through which
// Bricks pushes pool updates immediately on acceptance. The server decides
// each player against the pool it last saw and returns the proposal the
// instant the decision is made — it never batches and never waits on pool
// synchronization; the pool view may be stale and Bricks validates the
// proposal.
type A1Server struct {
	externalv1.UnimplementedExternalMatchmakingA1ServiceServer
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

// A2Server is the reference implementation of candidate shape A2: a unary
// submission with the pool piggybacked on every request. Each request
// therefore carries a fresh pool snapshot by construction; the server keeps
// no stream state beyond its decision core.
type A2Server struct {
	externalv1.UnimplementedExternalMatchmakingA2ServiceServer
	core *PoolMatchmaker
	opts serverOptions
}

// NewA2Server creates an A2 reference server with a decision core sized to
// matchSize.
func NewA2Server(matchSize int, opts ...ServerOption) *A2Server {
	return &A2Server{core: NewPoolMatchmaker(matchSize), opts: resolveServerOptions(opts)}
}

// SubmitPlayerWithPool decides the submitted player against the pool snapshot
// carried on the request and returns the proposal immediately.
func (s *A2Server) SubmitPlayerWithPool(_ context.Context, req *externalv1.SubmitPlayerWithPoolRequest) (*externalv1.SubmitPlayerWithPoolResponse, error) {
	s.opts.wait() // external-service response latency, if configured
	update, err := s.core.Decide(req.GetPlayer(), req.GetPool())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &externalv1.SubmitPlayerWithPoolResponse{Update: update}, nil
}

// BServer is the reference implementation of candidate shape B: batch
// submission. Bricks groups players into batches (batch size and wait
// deadline are worker-side controls) and submits each batch with a pool
// snapshot; the server returns one proposal per player, each the instant its
// decision is made.
type BServer struct {
	externalv1.UnimplementedExternalMatchmakingBServiceServer
	core *PoolMatchmaker
	opts serverOptions
}

// NewBServer creates a B reference server with a decision core sized to
// matchSize.
func NewBServer(matchSize int, opts ...ServerOption) *BServer {
	return &BServer{core: NewPoolMatchmaker(matchSize), opts: resolveServerOptions(opts)}
}

// SubmitBatch decides every player in the batch against the pool snapshot
// and returns the proposals in submission order.
func (s *BServer) SubmitBatch(_ context.Context, req *externalv1.SubmitBatchRequest) (*externalv1.SubmitBatchResponse, error) {
	s.opts.wait() // one service-latency hit covers the whole batch
	updates := make([]*externalv1.ProposedMatchUpdate, 0, len(req.GetPlayers()))
	for _, player := range req.GetPlayers() {
		update, err := s.core.Decide(player, req.GetPool())
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		updates = append(updates, update)
	}
	return &externalv1.SubmitBatchResponse{Updates: updates}, nil
}

// CServer is the reference implementation of candidate shape C: a
// bidirectional session. One long-lived stream multiplexes player
// submissions and pool updates; the server returns each proposal the instant
// its decision is made. Requests are processed in stream order, so a pool
// update always lands before the players submitted after it.
type CServer struct {
	externalv1.UnimplementedExternalMatchmakingCServiceServer
	core *PoolMatchmaker
	pool poolTracker
	opts serverOptions
}

// NewCServer creates a C reference server with a decision core sized to
// matchSize.
func NewCServer(matchSize int, opts ...ServerOption) *CServer {
	return &CServer{core: NewPoolMatchmaker(matchSize), opts: resolveServerOptions(opts)}
}

// Session multiplexes player submissions and pool updates over one
// bidirectional stream, answering each player with its proposal.
func (s *CServer) Session(stream grpc.BidiStreamingServer[externalv1.SessionRequest, externalv1.SessionResponse]) error {
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		switch msg := req.GetMessage().(type) {
		case *externalv1.SessionRequest_Player:
			s.opts.wait() // external-service response latency, if configured
			update, err := s.core.Decide(msg.Player, s.pool.snapshot())
			if err != nil {
				return status.Error(codes.Internal, err.Error())
			}
			if err := stream.Send(&externalv1.SessionResponse{Update: update}); err != nil {
				return err
			}
		case *externalv1.SessionRequest_Pool:
			s.pool.apply(msg.Pool)
		}
	}
}
