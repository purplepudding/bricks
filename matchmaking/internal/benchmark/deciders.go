package benchmark

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// playerInfo converts a core.Player into the external contract's read-only
// PlayerInfo payload.
func playerInfo(p core.Player) *externalv1.PlayerInfo {
	return &externalv1.PlayerInfo{
		Id:             p.ID,
		Address:        p.Address,
		LatencyMs:      int32(p.Latency),
		Region:         p.Region,
		QueuedAtUnixMs: p.CreatedAt.UnixMilli(),
	}
}

// StatsSource exposes the wire traffic a decider adapter accumulated during
// a benchmark run. A "request" is one gRPC message sent (unary call or stream
// message); bytes are the proto-encoded request/response sizes.
type StatsSource interface {
	Requests() int64
	Bytes() int64
}

// PoolLagStats is optionally implemented by adapters whose service decides
// against a asynchronously synced pool view (A1): VersionLag reports the
// average and maximum gap, at decision time, between the worker's fresh pool
// version and the last version the adapter pushed to the service.
type PoolLagStats interface {
	VersionLag() (avg float64, max uint64)
}

// a2Decider adapts the A2 wire shape (unary submission with the pool
// piggybacked) to the worker's per-player MatchDecider seam. Each decision is
// one unary call carrying a fresh pool snapshot by construction.
type a2Decider struct {
	client   externalv1.ExternalMatchmakingA2ServiceClient
	requests atomic.Int64
	bytes    atomic.Int64
}

func NewA2Decider(client externalv1.ExternalMatchmakingA2ServiceClient) *a2Decider {
	return &a2Decider{client: client}
}

func (d *a2Decider) Decide(ctx context.Context, player core.Player, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	req := &externalv1.SubmitPlayerWithPoolRequest{
		Player: playerInfo(player),
		Pool:   pool,
	}
	resp, err := d.client.SubmitPlayerWithPool(ctx, req)
	d.requests.Add(1)
	d.bytes.Add(int64(proto.Size(req)) + int64(proto.Size(resp)))
	if err != nil {
		return nil, err
	}
	return resp.GetUpdate(), nil
}

func (d *a2Decider) Requests() int64 { return d.requests.Load() }
func (d *a2Decider) Bytes() int64    { return d.bytes.Load() }

// a1Decider adapts the A1 wire shape (unary SubmitPlayer + client-streaming
// SyncPool) to the per-player seam. The adapter pushes every pool version the
// worker has seen onto the sync stream before submitting, so the service's
// view trails the worker's by the stream and processing lag — the staleness
// the benchmark quantifies. Sync failures are recorded and the submission
// continues (the guardrail validates whatever the service proposes).
type a1Decider struct {
	client externalv1.ExternalMatchmakingA1ServiceClient
	stream grpc.ClientStreamingClient[externalv1.SyncPoolRequest, externalv1.SyncPoolResponse]

	// mu guards the sync-stream state and lag counters below.
	mu           sync.Mutex
	pushed       uint64 // highest pool version pushed on the sync stream
	lagSum       uint64
	lagCount     uint64
	lagMax       uint64
	syncRequests int64
	syncBytes    int64

	requests atomic.Int64
	bytes    atomic.Int64
}

func NewA1Decider(ctx context.Context, client externalv1.ExternalMatchmakingA1ServiceClient) (*a1Decider, error) {
	stream, err := client.SyncPool(ctx)
	if err != nil {
		return nil, err
	}
	return &a1Decider{client: client, stream: stream}, nil
}

func (d *a1Decider) Decide(ctx context.Context, player core.Player, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	// Measure the version gap at decision time, then push the fresh pool.
	// A concurrent decision may have pushed a newer version than this snapshot
	// carries (snapshots are taken at dispatch, pushes happen under the
	// adapter lock); clamp the gap at zero instead of wrapping.
	d.mu.Lock()
	gap := int64(pool.GetVersion()) - int64(d.pushed)
	if gap < 0 {
		gap = 0
	}
	lag := uint64(gap)
	d.lagCount++
	d.lagSum += lag
	if lag > d.lagMax {
		d.lagMax = lag
	}
	if d.stream != nil && pool.GetVersion() > d.pushed {
		syncReq := &externalv1.SyncPoolRequest{Pool: pool}
		if err := d.stream.Send(syncReq); err != nil {
			// The sync stream is broken; stop pushing and let submissions
			// continue against whatever view the service still holds.
			d.stream = nil
		} else {
			d.pushed = pool.GetVersion()
			d.syncRequests++
			d.syncBytes += int64(proto.Size(syncReq))
		}
	}
	d.mu.Unlock()

	req := &externalv1.SubmitPlayerRequest{Player: playerInfo(player)}
	resp, err := d.client.SubmitPlayer(ctx, req)
	d.requests.Add(1)
	d.bytes.Add(int64(proto.Size(req)) + int64(proto.Size(resp)))
	if err != nil {
		return nil, err
	}
	return resp.GetUpdate(), nil
}

func (d *a1Decider) Bytes() int64 {
	d.mu.Lock()
	total := d.bytes.Load() + d.syncBytes
	d.mu.Unlock()
	return total
}

// Requests counts unary submissions plus sync-stream messages.
func (d *a1Decider) Requests() int64 { return d.requests.Load() + d.syncRequests }

func (d *a1Decider) VersionLag() (float64, uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lagCount == 0 {
		return 0, 0
	}
	return float64(d.lagSum) / float64(d.lagCount), d.lagMax
}

// bDecider adapts the B wire shape (batch submission) to the per-player seam.
// The worker's concurrent decisions feed a worker-side batcher: players wait
// for the batch deadline or size (whichever comes first), the batch is
// submitted with one pool snapshot, and each player receives its own
// proposal. The batch window is B's measured cost.
type bPending struct {
	player core.Player
	pool   *externalv1.MatchPool
	ctx    context.Context
	ch     chan batchResult
}

type batchResult struct {
	update *externalv1.ProposedMatchUpdate
	err    error
}

type bDecider struct {
	client externalv1.ExternalMatchmakingBServiceClient

	// mu guards the pending batch and flush timer.
	mu      sync.Mutex
	pending []bPending
	timer   *time.Timer
	batch   int
	wait    time.Duration

	requests atomic.Int64
	bytes    atomic.Int64
}

func NewBDecider(client externalv1.ExternalMatchmakingBServiceClient, batchSize int, maxWait time.Duration) *bDecider {
	return &bDecider{client: client, batch: batchSize, wait: maxWait}
}

func (d *bDecider) Decide(ctx context.Context, player core.Player, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	d.mu.Lock()
	p := bPending{player: player, pool: pool, ctx: ctx, ch: make(chan batchResult, 1)}
	d.pending = append(d.pending, p)
	started := d.timer != nil
	full := len(d.pending) >= d.batch
	if !started && !full {
		// First player of a fresh batch: arm the batch deadline.
		d.timer = time.AfterFunc(d.wait, func() { d.flush() })
	}
	d.mu.Unlock()

	if full {
		d.flush()
	}

	select {
	case res := <-p.ch:
		return res.update, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (d *bDecider) flush() {
	d.mu.Lock()
	batch := d.pending
	d.pending = nil
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.mu.Unlock()

	if len(batch) == 0 {
		return
	}

	// One pool snapshot for the batch: the most recent submission's.
	pool := batch[len(batch)-1].pool
	players := make([]*externalv1.PlayerInfo, 0, len(batch))
	for _, p := range batch {
		players = append(players, playerInfo(p.player))
	}
	req := &externalv1.SubmitBatchRequest{Players: players, Pool: pool}
	resp, err := d.client.SubmitBatch(batch[len(batch)-1].ctx, req)
	d.requests.Add(1)
	d.bytes.Add(int64(proto.Size(req)))
	if err == nil {
		d.bytes.Add(int64(proto.Size(resp)))
	}

	updates := resp.GetUpdates()
	for i, p := range batch {
		if err != nil {
			p.ch <- batchResult{err: err}
			continue
		}
		if i < len(updates) {
			p.ch <- batchResult{update: updates[i]}
		} else {
			p.ch <- batchResult{err: context.DeadlineExceeded}
		}
	}
}

func (d *bDecider) Requests() int64 { return d.requests.Load() }
func (d *bDecider) Bytes() int64    { return d.bytes.Load() }

// cDecider adapts the C wire shape (bidi session) to the per-player seam over
// one long-lived session stream: pool updates are multiplexed onto the stream
// whenever the worker's pool has advanced, and each player submission is
// answered on the same stream. The mutex serializes submission/response
// pairs so responses stay matched to players.
//
// Known limitation (to remove): the lockstep mutex defeats the pattern's
// design intent. C is meant to multiplex without client-side locking — the
// worker's guardrail is the safety net that rejects unacceptable matches —
// so submissions should pipeline and responses should be matched by player
// identity (the update carries placements), not by a per-pair lock. Until
// that is done, C's measured throughput is capped at one decision per
// session round-trip and its latency numbers are not representative of the
// pattern.
type cDecider struct {
	stream grpc.BidiStreamingClient[externalv1.SessionRequest, externalv1.SessionResponse]

	// mu serializes send/recv pairs on the shared session — a benchmark
	// artifact to remove: the pattern is designed to multiplex without
	// client-side locking (the guardrail rejects unacceptable matches).
	mu   sync.Mutex
	sent uint64 // highest pool version sent on the session

	requests atomic.Int64
	bytes    atomic.Int64
}

func NewCDecider(ctx context.Context, client externalv1.ExternalMatchmakingCServiceClient) (*cDecider, error) {
	stream, err := client.Session(ctx)
	if err != nil {
		return nil, err
	}
	return &cDecider{stream: stream}, nil
}

func (d *cDecider) Decide(ctx context.Context, player core.Player, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	// Piggyback a pool update when the worker's pool has advanced.
	if pool.GetVersion() > d.sent {
		poolReq := &externalv1.SessionRequest{
			Message: &externalv1.SessionRequest_Pool{Pool: pool},
		}
		if err := d.stream.Send(poolReq); err != nil {
			return nil, err
		}
		d.sent = pool.GetVersion()
		d.requests.Add(1)
		d.bytes.Add(int64(proto.Size(poolReq)))
	}

	playerReq := &externalv1.SessionRequest{
		Message: &externalv1.SessionRequest_Player{Player: playerInfo(player)},
	}
	if err := d.stream.Send(playerReq); err != nil {
		return nil, err
	}
	d.requests.Add(1)
	d.bytes.Add(int64(proto.Size(playerReq)))

	resp, err := d.stream.Recv()
	if err != nil {
		return nil, err
	}
	d.bytes.Add(int64(proto.Size(resp)))
	return resp.GetUpdate(), nil
}

func (d *cDecider) Requests() int64 { return d.requests.Load() }
func (d *cDecider) Bytes() int64    { return d.bytes.Load() }
