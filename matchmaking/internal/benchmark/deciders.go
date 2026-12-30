package benchmark

import (
	"context"
	"sync"
	"sync/atomic"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/worker"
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

// StatsSource exposes the wire traffic a decider accumulated during a
// benchmark run. A "request" is one gRPC message sent (unary call or stream
// message); bytes are the proto-encoded request/response sizes.
type StatsSource interface {
	Requests() int64
	Bytes() int64
}

// PoolLagStats is optionally implemented by deciders whose service decides
// against an asynchronously synced pool view (the synced-pool shape):
// VersionLag reports the average and maximum gap, at decision time, between
// the worker's fresh pool version and the last version accounted for on the
// sync stream.
type PoolLagStats interface {
	VersionLag() (avg float64, max uint64)
}

// measuredDecider wraps a match decider with the benchmark's wire-traffic and
// pool-lag accounting. In the rig it wraps the production synced-pool decider
// (worker.NewDeciderFromConn), so every decision runs the shipped client code
// unchanged — the rig measures the production path, not a parallel copy — and
// the wrapper only observes: one unary submission per decision and one
// sync-stream message per pool version advance are counted with their
// proto-encoded sizes, and the version gap at decision time (the worker's pool
// version minus the last version accounted for) is aggregated as the rig's
// pool-lag signal.
type measuredDecider struct {
	inner worker.MatchDecider

	// mu guards the sync accounting and lag counters below.
	mu           sync.Mutex
	pushed       uint64 // highest pool version accounted for on the sync stream
	lagSum       uint64
	lagCount     uint64
	lagMax       uint64
	syncRequests int64
	syncBytes    int64

	requests atomic.Int64
	bytes    atomic.Int64
}

// NewMeasuredDecider wraps decider with the rig's traffic and lag accounting.
func NewMeasuredDecider(decider worker.MatchDecider) *measuredDecider {
	return &measuredDecider{inner: decider}
}

// Decide accounts the decision's wire traffic, then delegates it unchanged to
// the wrapped decider: the sync-stream message the contract emits when the
// pool view advances, and the submission that follows.
func (m *measuredDecider) Decide(ctx context.Context, player core.Player, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	// Account the version gap at decision time, then the sync message for
	// this snapshot. A concurrent decision may have accounted for a newer
	// version than this snapshot carries (snapshots are taken at dispatch,
	// accounting happens here); clamp the gap at zero instead of wrapping.
	m.mu.Lock()
	gap := int64(pool.GetVersion()) - int64(m.pushed)
	if gap < 0 {
		gap = 0
	}
	lag := uint64(gap)
	m.lagCount++
	m.lagSum += lag
	if lag > m.lagMax {
		m.lagMax = lag
	}
	if pool.GetVersion() > m.pushed {
		syncReq := &externalv1.SyncPoolRequest{Pool: pool}
		m.syncRequests++
		m.syncBytes += int64(proto.Size(syncReq))
		m.pushed = pool.GetVersion()
	}
	m.mu.Unlock()

	update, err := m.inner.Decide(ctx, player, pool)

	// Account the submission: the request always goes out, the response is
	// counted when one comes back.
	req := &externalv1.SubmitPlayerRequest{Player: playerInfo(player)}
	m.requests.Add(1)
	m.bytes.Add(int64(proto.Size(req)))
	if err == nil {
		resp := &externalv1.SubmitPlayerResponse{Update: update}
		m.bytes.Add(int64(proto.Size(resp)))
	}
	return update, err
}

func (m *measuredDecider) Bytes() int64 {
	m.mu.Lock()
	total := m.bytes.Load() + m.syncBytes
	m.mu.Unlock()
	return total
}

// Requests counts unary submissions plus sync-stream messages.
func (m *measuredDecider) Requests() int64 { return m.requests.Load() + m.syncRequests }

func (m *measuredDecider) VersionLag() (float64, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lagCount == 0 {
		return 0, 0
	}
	return float64(m.lagSum) / float64(m.lagCount), m.lagMax
}
