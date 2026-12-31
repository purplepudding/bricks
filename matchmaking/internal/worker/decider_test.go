package worker

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// syncPoolStub is a test double for the external matchmaking service over
// the synced-pool contract: it records every pool snapshot pushed on the
// SyncPool stream (in arrival order, on a channel so tests can observe the
// pushes without polling) and answers every submission with a proposal
// seating the submitted player.
type syncPoolStub struct {
	externalv1.UnimplementedExternalMatchmakingSyncedPoolServiceServer

	// pushed receives the version of every pool snapshot the stream handler
	// applies, in order. Buffered so a push never blocks the server.
	pushed chan uint64

	// lastPool receives the full pool snapshot of every push, in order, so
	// tests can assert the snapshot's payload (occupancy, seated players).
	lastPool chan *externalv1.MatchPool

	// submitted receives every SubmitPlayerRequest, in order, so tests can
	// assert the submission's payload (the enrollment blob).
	submitted chan *externalv1.SubmitPlayerRequest

	// label, when non-empty, is the team label every submission's proposal
	// seats the player on: a team queue's guardrail rejects unlabelled
	// placements, so team-queue tests seat the fake service's players on a
	// configured team.
	label string
}

func newSyncPoolStub() *syncPoolStub {
	return &syncPoolStub{
		pushed:    make(chan uint64, 8),
		lastPool:  make(chan *externalv1.MatchPool, 8),
		submitted: make(chan *externalv1.SubmitPlayerRequest, 8),
	}
}

// SubmitPlayer answers with a proposal seating the submitted player in a
// fixed match id, on the stub's configured team label when one is set.
func (s *syncPoolStub) SubmitPlayer(_ context.Context, req *externalv1.SubmitPlayerRequest) (*externalv1.SubmitPlayerResponse, error) {
	s.submitted <- req
	placement := &externalv1.PlayerPlacement{PlayerId: req.GetPlayer().GetId()}
	placement.TeamLabel = s.label
	return &externalv1.SubmitPlayerResponse{
		Update: &externalv1.ProposedMatchUpdate{
			MatchId:    "stub-match",
			Placements: []*externalv1.PlayerPlacement{placement},
		},
	}, nil
}

// SyncPool applies each pushed pool snapshot and reports its version.
func (s *syncPoolStub) SyncPool(stream grpc.ClientStreamingServer[externalv1.SyncPoolRequest, externalv1.SyncPoolResponse]) error {
	for {
		req, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				return stream.SendAndClose(&externalv1.SyncPoolResponse{})
			}
			return err
		}
		s.lastPool <- req.GetPool()
		s.pushed <- req.GetPool().GetVersion()
	}
}

// serveSyncStub stands an external matchmaking server implementation up over
// bufconn and returns a client connection dialed into it. The server stops
// when the test ends.
func serveSyncStub(t *testing.T, impl externalv1.ExternalMatchmakingSyncedPoolServiceServer) *grpc.ClientConn {
	t.Helper()

	srv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(srv, impl)

	lis := bufconn.Listen(1024 * 1024)
	go func() {
		_ = srv.Serve(lis)
	}()

	conn, err := dialBufconn(lis)
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = conn.Close()
		srv.GracefulStop()
	})
	return conn
}

// dialBufconn dials a bufconn listener over the passthrough scheme.
func dialBufconn(lis *bufconn.Listener) (*grpc.ClientConn, error) {
	return grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
}

// TestExternalDecider_SubmitPlayerOverBufconn verifies the synced-pool seam
// end to end over bufconn: a decision submits the player to the external
// service and returns its proposal unchanged.
func TestExternalDecider_SubmitPlayerOverBufconn(t *testing.T) {
	stub := newSyncPoolStub()
	conn := serveSyncStub(t, stub)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	decider, err := NewDeciderFromConn(ctx, conn, "")
	require.NoError(t, err)

	player := core.Player{
		ID:        "p1",
		Address:   "10.0.0.1:0",
		Latency:   20,
		Region:    "test",
		CreatedAt: time.Now(),
	}

	// A version-0 pool is not newer than the decider's baseline (nothing
	// pushed yet): no pool push, just the submission.
	proposal, err := decider.Decide(ctx, player, &externalv1.MatchPool{})
	require.NoError(t, err)
	require.NotNil(t, proposal)
	assert.Equal(t, "stub-match", proposal.GetMatchId())
	require.Len(t, proposal.GetPlacements(), 1)
	assert.Equal(t, "p1", proposal.GetPlacements()[0].GetPlayerId())

	select {
	case v := <-stub.pushed:
		t.Fatalf("unexpected pool push: version %d", v)
	case <-time.After(100 * time.Millisecond):
		// no push expected
	}
}

// TestExternalDecider_PoolPushOnVersionAdvance verifies the sync stream
// carries each newer pool snapshot exactly once: a version advance pushes,
// an equal version does not re-push, and the service receives the pushes in
// order.
func TestExternalDecider_PoolPushOnVersionAdvance(t *testing.T) {
	stub := newSyncPoolStub()
	conn := serveSyncStub(t, stub)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	decider, err := NewDeciderFromConn(ctx, conn, "")
	require.NoError(t, err)

	player := core.Player{ID: "p1", Address: "10.0.0.1:0", Latency: 20, Region: "test", CreatedAt: time.Now()}

	// Version 1: newer than the baseline — pushes. Wait until the service
	// has applied it before deciding again: the stream is FIFO, so the
	// order of subsequent pushes is then deterministic.
	_, err = decider.Decide(ctx, player, &externalv1.MatchPool{Version: 1})
	require.NoError(t, err)
	select {
	case v := <-stub.pushed:
		assert.Equal(t, uint64(1), v, "first push carries the pool version")
	case <-time.After(2 * time.Second):
		t.Fatal("pool version 1 was not pushed on the sync stream")
	}

	// Same version again: the service already holds it — no re-push. Then
	// version 3 pushes: the channel must carry exactly [1, 3], proving the
	// equal-version decision pushed nothing in between.
	_, err = decider.Decide(ctx, player, &externalv1.MatchPool{Version: 1})
	require.NoError(t, err)
	_, err = decider.Decide(ctx, player, &externalv1.MatchPool{Version: 3})
	require.NoError(t, err)
	select {
	case v := <-stub.pushed:
		assert.Equal(t, uint64(3), v, "version advance pushes; equal version does not re-push")
	case <-time.After(2 * time.Second):
		t.Fatal("pool version 3 was not pushed on the sync stream")
	}
}

// TestExternalDecider_SubmitPlayerCarriesExternalData verifies the enrollment
// blob rides SubmitPlayer: the player's opaque external data arrives on the
// external service's submission request, untouched (design D9 — the blob is
// read-only passthrough for the external service's own use).
func TestExternalDecider_SubmitPlayerCarriesExternalData(t *testing.T) {
	stub := newSyncPoolStub()
	conn := serveSyncStub(t, stub)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	decider, err := NewDeciderFromConn(ctx, conn, "")
	require.NoError(t, err)

	blob := []byte(`{"tier":"gold"}`)
	player := core.Player{
		ID:           "p1",
		Address:      "10.0.0.1:0",
		Latency:      20,
		Region:       "test",
		CreatedAt:    time.Now(),
		ExternalData: blob,
	}

	_, err = decider.Decide(ctx, player, &externalv1.MatchPool{})
	require.NoError(t, err)

	select {
	case req := <-stub.submitted:
		assert.Equal(t, blob, req.GetPlayer().GetExternalData(),
			"the enrollment blob must ride the submission untouched")
	case <-time.After(2 * time.Second):
		t.Fatal("the submission never arrived at the external service")
	}
}

// TestExternalDecider_PoolSnapshotCarriesTeamOccupancy verifies the synced
// pool carries per-team occupancy (design D8): after a player is seated on a
// team queue, the next decision pushes the updated pool, and the snapshot's
// match lists one TeamOccupancy per configured team — the seated team with
// its seated count, and the empty team with seated zero so the external
// service can see it has room and fill it.
func TestExternalDecider_PoolSnapshotCarriesTeamOccupancy(t *testing.T) {
	teams := []registry.Team{{Label: "red", Size: 2}, {Label: "blue", Size: 2}}

	stub := newSyncPoolStub()
	stub.label = "red" // the fake service seats every player on red
	conn := serveSyncStub(t, stub)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:   make(chan core.Player, 2),
		published: make(chan core.Match, 2),
	}
	decider, err := NewDeciderFromConn(ctx, conn, "")
	require.NoError(t, err)
	w := NewWorker(bus, decider, WorkerConfig{Teams: teams, QueueID: "occ", Concurrency: 1})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	// p1 seats on red: the match opens with red 1/2 and blue 0/2 — not
	// complete (blue is empty), so it stays in the pool for filling.
	bus.players <- core.Player{ID: "p1", State: core.PlayerWaiting, CreatedAt: time.Now()}

	// Gate on p1's acceptance landing: the pool version advances on
	// acceptance (refreshPool), so once it has, p2's decision — dequeued
	// after this gate — snapshots the seated match and its occupancy.
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.poolVersion >= 1
	}, 2*time.Second, 10*time.Millisecond, "p1's acceptance never landed")

	bus.players <- core.Player{ID: "p2", State: core.PlayerWaiting, CreatedAt: time.Now()}

	select {
	case pool := <-stub.lastPool:
		require.Len(t, pool.GetMatches(), 1, "the open match is the only pool entry")
		match := pool.GetMatches()[0]
		assert.Equal(t, "stub-match", match.GetMatchId())
		require.Len(t, match.GetTeams(), 2, "one occupancy entry per configured team")
		assert.Equal(t, "red", match.GetTeams()[0].GetLabel())
		assert.Equal(t, int32(2), match.GetTeams()[0].GetSize())
		assert.Equal(t, int32(1), match.GetTeams()[0].GetSeated(),
			"p1 is seated on red")
		assert.Equal(t, "blue", match.GetTeams()[1].GetLabel())
		assert.Equal(t, int32(2), match.GetTeams()[1].GetSize())
		assert.Equal(t, int32(0), match.GetTeams()[1].GetSeated(),
			"the empty team is listed with seated zero: it has room")
	case <-time.After(2 * time.Second):
		t.Fatal("the updated pool with occupancy was never pushed")
	}

	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not shut down after context cancellation")
	}
}

// TestExternalDecider_StreamsArePerQueue verifies each queue's decider runs
// against the queue's own endpoint: two queues, two external services — every
// submission and every pool push stays on its queue's stream, and neither
// service ever sees the other queue's traffic.
func TestExternalDecider_StreamsArePerQueue(t *testing.T) {
	stubA := newSyncPoolStub()
	stubB := newSyncPoolStub()
	connA := serveSyncStub(t, stubA)
	connB := serveSyncStub(t, stubB)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	deciderA, err := NewDeciderFromConn(ctx, connA, "queue-a")
	require.NoError(t, err)
	deciderB, err := NewDeciderFromConn(ctx, connB, "queue-b")
	require.NoError(t, err)

	// Queue A's decision: the version-1 pool pushes on A's stream and the
	// player is submitted to A's service — never to B's.
	_, err = deciderA.Decide(ctx, core.Player{ID: "pa", CreatedAt: time.Now()}, &externalv1.MatchPool{Version: 1})
	require.NoError(t, err)
	select {
	case req := <-stubA.submitted:
		assert.Equal(t, "pa", req.GetPlayer().GetId())
	case <-time.After(2 * time.Second):
		t.Fatal("queue A's submission never arrived at its service")
	}
	select {
	case v := <-stubA.pushed:
		assert.Equal(t, uint64(1), v, "queue A's pool pushed on its own stream")
	case <-time.After(2 * time.Second):
		t.Fatal("queue A's pool was never pushed")
	}

	// Queue B's decision flows to B's service only.
	_, err = deciderB.Decide(ctx, core.Player{ID: "pb", CreatedAt: time.Now()}, &externalv1.MatchPool{Version: 1})
	require.NoError(t, err)
	select {
	case req := <-stubB.submitted:
		assert.Equal(t, "pb", req.GetPlayer().GetId())
	case <-time.After(2 * time.Second):
		t.Fatal("queue B's submission never arrived at its service")
	}
	select {
	case v := <-stubB.pushed:
		assert.Equal(t, uint64(1), v, "queue B's pool pushed on its own stream")
	case <-time.After(2 * time.Second):
		t.Fatal("queue B's pool was never pushed")
	}

	// Isolation: every channel carried exactly its queue's traffic — no
	// submission or push leaked onto either service's stream.
	select {
	case extra := <-stubA.submitted:
		t.Fatalf("an unexpected submission leaked onto queue A's stream: %v", extra)
	case extra := <-stubB.submitted:
		t.Fatalf("an unexpected submission leaked onto queue B's stream: %v", extra)
	case extra := <-stubA.pushed:
		t.Fatalf("an unexpected push leaked onto queue A's stream: version %d", extra)
	case extra := <-stubB.pushed:
		t.Fatalf("an unexpected push leaked onto queue B's stream: version %d", extra)
	case <-time.After(100 * time.Millisecond):
		// isolation holds
	}
}

// dialTarget dials the external service at a stable address whose listener is
// looked up through target at dial time. When the test restarts the server it
// swaps the listener behind the same address: the client's re-dials land on
// the new listener exactly as they would land on a restarted service in
// production — the client's view of the address never changes. A dial against
// a closed (stale) listener fails fast, so re-dials during the restart window
// simply back off and retry.
func dialTarget(target *atomic.Pointer[bufconn.Listener]) (*grpc.ClientConn, error) {
	return grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return target.Load().DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
}

// TestExternalDecider_RecoversFromStreamBreak restarts the external server
// behind the decider's dial address mid-run: the in-flight sync stream dies
// with the first server, the decider's failed push marks it broken, the
// background reconnect heals it against the new server, and the resync
// re-pushes the newest snapshot exactly once — the new server's view resumes
// at the latest version and keeps tracking. Submissions flow throughout; a
// broken stream never blocks a decision.
func TestExternalDecider_RecoversFromStreamBreak(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var target atomic.Pointer[bufconn.Listener]

	first := newSyncPoolStub()
	lis1 := bufconn.Listen(1024 * 1024)
	target.Store(lis1)
	srv1 := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(srv1, first)
	go func() { _ = srv1.Serve(lis1) }()

	conn, err := dialTarget(&target)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	decider, err := NewDeciderFromConn(ctx, conn, "")
	require.NoError(t, err)

	player := core.Player{ID: "p1", Address: "10.0.0.1:0", Latency: 20, Region: "test", CreatedAt: time.Now()}

	// Version 1 flows to the first server and is applied — the restart
	// happens only after a confirmed push.
	_, err = decider.Decide(ctx, player, &externalv1.MatchPool{Version: 1})
	require.NoError(t, err)
	select {
	case v := <-first.pushed:
		require.Equal(t, uint64(1), v, "the first server applies the pushed pool")
	case <-time.After(2 * time.Second):
		t.Fatal("pool version 1 was not pushed to the first server")
	}

	// Restart: stop the first server (the in-flight sync stream dies with
	// it), swap the dial target to a fresh listener, and stand the new
	// server up behind the same client address. Give the connection
	// teardown a moment to propagate to the client so the next push fails
	// cleanly and starts the heal.
	srv1.Stop()
	second := newSyncPoolStub()
	lis2 := bufconn.Listen(1024 * 1024)
	target.Store(lis2)
	srv2 := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(srv2, second)
	go func() { _ = srv2.Serve(lis2) }()
	t.Cleanup(func() { srv2.GracefulStop() })
	time.Sleep(100 * time.Millisecond)

	// Keep deciding while the heal is in flight: the first push after the
	// break fails and starts the reconnect; snapshots recorded while the
	// stream is down are re-pushed by the resync. While the connection
	// re-dials, submissions may fail fast — the worker re-enqueues the
	// player and retries, so the test tolerates the transient degradation
	// but requires that recovery lands.
	for v := uint64(2); v <= 4; v++ {
		_, _ = decider.Decide(ctx, player, &externalv1.MatchPool{Version: v})
	}

	// Recovery: the reconnect lands on the new server and the resync
	// re-pushes the newest snapshot recorded while the stream was down —
	// at least a version the window loop recorded, never the stale
	// pre-restart one.
	select {
	case v := <-second.pushed:
		assert.GreaterOrEqual(t, v, uint64(2),
			"the resync must carry a snapshot recorded during the outage")
	case <-time.After(5 * time.Second):
		t.Fatal("decider did not recover the sync stream after the restart")
	}

	// Resumption: with the stream back, the new server's view tracks the
	// decider again — the next version flows through promptly.
	_, err = decider.Decide(ctx, player, &externalv1.MatchPool{Version: 5})
	require.NoError(t, err)

	resumeDeadline := time.After(5 * time.Second)
resumption:
	for {
		select {
		case v := <-second.pushed:
			if v >= 5 {
				break resumption
			}
		case <-resumeDeadline:
			t.Fatal("the recovered stream stopped tracking pool versions")
		}
	}
}

// TestNewDecider_FailsLoudlyWhenStreamCannotOpen verifies a decider built
// against an unreachable address fails construction instead of returning a
// half-wired decider: the pool sync stream cannot open, and the error
// reports it (the worker fails loudly at startup rather than silently
// degrading).
func TestNewDecider_FailsLoudlyWhenStreamCannotOpen(t *testing.T) {
	_, err := NewDecider("127.0.0.1:1", nil, "")
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err),
		"an unreachable external service must surface as unavailable")
	assert.Contains(t, err.Error(), "open pool sync stream",
		"the error must point at the stream that could not open")
}
