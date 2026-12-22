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
// one long-lived session stream. Submissions pipeline with no client-side
// locking — the pattern's design intent: each Decide registers a waiter keyed
// by player identity and queues its submission, a sender goroutine owns the
// stream's send direction (gRPC streams require a single sender), and a
// receiver goroutine demultiplexes proposals by player identity (the update
// carries the placements it seats), so responses may arrive in any order and
// one slow decision never blocks the session. Stale or colliding proposals
// are not prevented here: they flow to the worker's guardrail, the safety net
// that rejects them and re-matches the players.
type cDecider struct {
	stream grpc.BidiStreamingClient[externalv1.SessionRequest, externalv1.SessionResponse]

	// sendCh queues submissions for the sender goroutine.
	sendCh chan cSubmission

	// waiters routes each player's decision result to its Decide call by
	// player identity. A sync.Map, not a lock: nothing serializes the
	// submissions.
	waiters sync.Map // player id -> chan cResult

	// killOnce publishes the stream's death exactly once; deadErr is written
	// inside the Once before the close, and Decide reads it only after
	// observing the closed channel (the close carries the happens-before).
	killOnce   sync.Once
	streamDead chan struct{}
	deadErr    error

	// sent is the highest pool version pushed on the session. Owned by the
	// sender goroutine — the single writer needs no lock.
	sent uint64

	requests atomic.Int64
	bytes    atomic.Int64
}

// cSubmission is one queued player submission: the player to decide, a pool
// snapshot to piggyback ahead of it (nil when nothing newer was pushed), and
// the channel its decision result arrives on.
type cSubmission struct {
	player *externalv1.PlayerInfo
	pool   *externalv1.MatchPool
	ch     chan cResult
}

// cResult carries one decision outcome: the proposed update, or the error
// that prevented one.
type cResult struct {
	update *externalv1.ProposedMatchUpdate
	err    error
}

func NewCDecider(ctx context.Context, client externalv1.ExternalMatchmakingCServiceClient) (*cDecider, error) {
	stream, err := client.Session(ctx)
	if err != nil {
		return nil, err
	}
	d := &cDecider{
		stream:     stream,
		sendCh:     make(chan cSubmission, 256),
		streamDead: make(chan struct{}),
	}
	go d.sendLoop()
	go d.recvLoop()
	return d, nil
}

// Decide queues the player's submission on the shared session and waits for
// the proposal the receiver demultiplexes to it. The caller's context bounds
// the wait; if the stream breaks, the decision fails with the stream's error
// (the worker's guardrail/retry semantics cover the failure).
func (d *cDecider) Decide(ctx context.Context, player core.Player, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	// Register the waiter before queueing: the receiver routes by player
	// identity, so a proposal can arrive the instant it is sent, in any
	// order relative to other players' proposals.
	ch := make(chan cResult, 1)
	d.waiters.Store(player.ID, ch)

	select {
	case d.sendCh <- cSubmission{player: playerInfo(player), pool: pool, ch: ch}:
	case <-d.streamDead:
		d.waiters.Delete(player.ID)
		return nil, d.deadErr
	case <-ctx.Done():
		d.waiters.Delete(player.ID)
		return nil, ctx.Err()
	}

	select {
	case res := <-ch:
		return res.update, res.err
	case <-d.streamDead:
		// The stream broke with the decision in flight: a proposal that
		// already landed wins; otherwise the decision failed.
		select {
		case res := <-ch:
			return res.update, res.err
		default:
			d.waiters.Delete(player.ID)
			return nil, d.deadErr
		}
	case <-ctx.Done():
		d.waiters.Delete(player.ID)
		return nil, ctx.Err()
	}
}

// sendLoop owns the stream's send direction: it piggybacks a pool update when
// a submission carries a newer snapshot than the last one pushed, then sends
// the player. Pool pushes stay monotonic without a lock because this goroutine
// is the only reader and writer of sent.
func (d *cDecider) sendLoop() {
	for {
		sub := <-d.sendCh
		if sub.pool != nil && sub.pool.GetVersion() > d.sent {
			poolReq := &externalv1.SessionRequest{
				Message: &externalv1.SessionRequest_Pool{Pool: sub.pool},
			}
			if err := d.stream.Send(poolReq); err != nil {
				d.killStream(err)
				return
			}
			d.sent = sub.pool.GetVersion()
			d.requests.Add(1)
			d.bytes.Add(int64(proto.Size(poolReq)))
		}
		playerReq := &externalv1.SessionRequest{
			Message: &externalv1.SessionRequest_Player{Player: sub.player},
		}
		if err := d.stream.Send(playerReq); err != nil {
			d.killStream(err)
			return
		}
		d.requests.Add(1)
		d.bytes.Add(int64(proto.Size(playerReq)))
	}
}

// recvLoop owns the stream's receive direction: it counts response traffic
// and routes each proposal to the waiter registered for the player it seats.
// An unreadable stream publishes its death so every in-flight decision fails
// instead of hanging.
func (d *cDecider) recvLoop() {
	for {
		resp, err := d.stream.Recv()
		if err != nil {
			d.killStream(err)
			return
		}
		d.bytes.Add(int64(proto.Size(resp)))
		// Demultiplex by player identity: the proposal carries the player it
		// seats, so responses need not arrive in submission order.
		var id string
		if update := resp.GetUpdate(); update != nil && len(update.GetPlacements()) > 0 {
			id = update.GetPlacements()[0].GetPlayerId()
		}
		if v, ok := d.waiters.LoadAndDelete(id); ok {
			if ch, ok := v.(chan cResult); ok {
				// Buffered by one: delivery never blocks, even if the waiter
				// has already given up (its context expired).
				ch <- cResult{update: resp.GetUpdate()}
			}
		}
	}
}

// killStream publishes the stream's death exactly once. deadErr is written
// inside the Once before the close; readers observe the closed channel first,
// so the close carries the happens-before edge.
func (d *cDecider) killStream(err error) {
	d.killOnce.Do(func() {
		d.deadErr = err
		close(d.streamDead)
	})
}

func (d *cDecider) Requests() int64 { return d.requests.Load() }
func (d *cDecider) Bytes() int64    { return d.bytes.Load() }
