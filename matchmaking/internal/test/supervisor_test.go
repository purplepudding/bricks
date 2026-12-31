package test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	allocatorv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/allocator"
	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	matchmakingv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/external"
	"github.com/purplepudding/bricks/matchmaking/internal/grpcsvc"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/purplepudding/bricks/matchmaking/internal/supervisor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"
)

// The match stream's name and per-player subjects are hardcoded here: the
// production bus's name constants are unexported, and its SubscribeMatch is
// a placeholder that closes immediately, so these tests observe the publish
// path at the JetStream stream level — the same messages any subscriber
// would receive.
const (
	supervisorMatchStream       = "matchmaking-matches"
	supervisorMatchFoundSubject = "matchmaking.match.found.%s"
	supervisorDissolvedSubject  = "matchmaking.match.dissolved.%s"
)

// queuesSnapshot builds a settings snapshot configuring the given queue
// objects, preserving order. An empty list is a valid registry — zero
// queues: the supervisor runs no queues rather than a silent fallback
// (design D6).
func queuesSnapshot(t *testing.T, queues ...map[string]any) map[string]*structpb.Value {
	t.Helper()

	entries := make([]any, 0, len(queues))
	for _, queue := range queues {
		entries = append(entries, queue)
	}

	list, err := structpb.NewList(entries)
	require.NoError(t, err)

	return map[string]*structpb.Value{
		registry.SettingsKey: {
			Kind: &structpb.Value_ListValue{ListValue: list},
		},
	}
}

// publishedOnSubject returns the match published on the match stream under
// the given subject, or nil when nothing has been published; a non-nil error
// reports a failure reading the stream. It reads through a fresh ephemeral
// pull consumer filtered to the subject. It takes no *testing.T and asserts
// nothing: callers invoke it from require.Eventually's goroutine, where fatal
// assertions do not belong.
func publishedOnSubject(js jetstream.JetStream, subject string) (*core.Match, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	stream, err := js.Stream(ctx, supervisorMatchStream)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		// The stream is created on the first publish: nothing published yet.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open match stream: %w", err)
	}

	consumer, err := stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		FilterSubject: subject,
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	if err != nil {
		return nil, fmt.Errorf("create match consumer for %s: %w", subject, err)
	}

	batch, err := consumer.Fetch(1, jetstream.FetchMaxWait(500*time.Millisecond))
	if err != nil {
		// The window elapsed with no match for this subject: nothing published.
		return nil, nil
	}

	select {
	case msg, ok := <-batch.Messages():
		if !ok {
			return nil, nil
		}
		var match core.Match
		if err := json.Unmarshal(msg.Data(), &match); err != nil {
			return nil, fmt.Errorf("decode published match for %s: %w", subject, err)
		}
		return &match, nil
	case <-ctx.Done():
		return nil, nil
	}
}

// publishedMatch returns the match published for playerID on the match stream
// (its match-found subject), or nil when nothing has been published for that
// player; a non-nil error reports a failure reading the stream.
func publishedMatch(js jetstream.JetStream, playerID string) (*core.Match, error) {
	return publishedOnSubject(js, fmt.Sprintf(supervisorMatchFoundSubject, playerID))
}

// publishedDissolved returns the match published for playerID on the match
// stream's dissolution subject, or nil when nothing has been published for
// that player; a non-nil error reports a failure reading the stream. Queue
// retirement signals it to players still waiting when a queue is removed.
func publishedDissolved(js jetstream.JetStream, playerID string) (*core.Match, error) {
	return publishedOnSubject(js, fmt.Sprintf(supervisorDissolvedSubject, playerID))
}

// serveGRPC serves srv on a fresh local TCP port and returns its address.
// The supervisor dials queue-configured endpoints over the real network
// stack, so the stubs need real addresses rather than an in-process
// bufconn.
func serveGRPC(t *testing.T, srv *grpc.Server) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		_ = lis.Close()
		srv.GracefulStop()
	})
	return lis.Addr().String()
}

// soloSyncStub is the external matchmaking stub for the supervisor's decider
// seam: every submission seats its player into one tracked match on the
// queue's configured team, so a solo-team queue's match completes on the
// first player and flows through the allocation seam.
type soloSyncStub struct {
	externalv1.UnimplementedExternalMatchmakingSyncedPoolServiceServer
}

func (s *soloSyncStub) SubmitPlayer(_ context.Context, req *externalv1.SubmitPlayerRequest) (*externalv1.SubmitPlayerResponse, error) {
	return &externalv1.SubmitPlayerResponse{
		Update: &externalv1.ProposedMatchUpdate{
			MatchId: "solo-match",
			Placements: []*externalv1.PlayerPlacement{
				{PlayerId: req.GetPlayer().GetId(), TeamLabel: "red"},
			},
		},
	}, nil
}

func (s *soloSyncStub) SyncPool(stream grpc.ClientStreamingServer[externalv1.SyncPoolRequest, externalv1.SyncPoolResponse]) error {
	for {
		if _, err := stream.Recv(); err != nil {
			if err == io.EOF {
				return stream.SendAndClose(&externalv1.SyncPoolResponse{})
			}
			return err
		}
	}
}

// failingSyncStub is the external matchmaking stub for queue retirement's
// wait phase: every submission fails with Unavailable, so the worker's
// decisions error out and players are never seated — they remain listed
// waiters on the queue no matter the dequeue timing. That makes the
// retirement's waiter signal deterministic: the player is a waiter whether
// the worker dequeued it before retirement or not.
type failingSyncStub struct {
	externalv1.UnimplementedExternalMatchmakingSyncedPoolServiceServer
}

func (s *failingSyncStub) SubmitPlayer(_ context.Context, _ *externalv1.SubmitPlayerRequest) (*externalv1.SubmitPlayerResponse, error) {
	return nil, status.Error(codes.Unavailable, "external matchmaking is unavailable")
}

func (s *failingSyncStub) SyncPool(stream grpc.ClientStreamingServer[externalv1.SyncPoolRequest, externalv1.SyncPoolResponse]) error {
	for {
		if _, err := stream.Recv(); err != nil {
			if err == io.EOF {
				return stream.SendAndClose(&externalv1.SyncPoolResponse{})
			}
			return err
		}
	}
}

// blockingAllocatorStub is the external allocator stub for queue retirement's
// in-progress phase: it signals that an allocation call arrived, then holds
// the call until released. The test retires the queue mid-allocation and
// releases afterwards, proving a match in progress still completes through
// allocation and publishes rather than being abandoned (design D6).
type blockingAllocatorStub struct {
	allocatorv1.UnimplementedServerAllocatorServiceServer

	// entered signals (once) that an allocation call arrived.
	enteredOnce sync.Once
	entered     chan struct{}
	// release, once closed, lets the held call return.
	release chan struct{}

	server allocatorv1.Server
}

func (s *blockingAllocatorStub) AllocateServer(ctx context.Context, req *allocatorv1.AllocateServerRequest) (*allocatorv1.AllocateServerResponse, error) {
	s.enteredOnce.Do(func() { close(s.entered) })
	select {
	case <-s.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &allocatorv1.AllocateServerResponse{
		MatchId: req.GetMatchId(),
		Server:  &s.server,
	}, nil
}

// TestIntegration_Supervisor_PlayerQueueLifecycle verifies the supervisor's
// reconciliation end to end against the real stack: a queue added to the
// live registry gets its match worker started, and the worker matches
// players enqueued on it; a queue removed from the registry gets its worker
// stopped, and players enqueued afterwards wait unprocessed; re-adding the
// queue restarts the worker and the waiting players are matched again. It
// runs hermetically over an embedded NATS server so it needs no deployed
// environment.
func TestIntegration_Supervisor_PlayerQueueLifecycle(t *testing.T) {
	opts := natsserver.DefaultTestOptions
	opts.Port = -1 // random port to avoid clashes with a locally running NATS
	opts.JetStream = true
	opts.StoreDir = t.TempDir()
	srv := natsserver.RunServer(&opts)
	t.Cleanup(srv.Shutdown)

	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	js, err := jetstream.New(nc)
	require.NoError(t, err)

	bus := core.NewNATSBus(js)
	live := registry.NewLive()
	sup := supervisor.New(bus, live)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = sup.Run(ctx) }()

	const queueID = "alpha"
	alpha := map[string]any{
		registry.FieldQueueID: queueID,
		registry.FieldTeams: []any{
			map[string]any{
				registry.FieldTeamLabel: "solo",
				registry.FieldTeamSize:  float64(1),
			},
		},
	}

	// Adding the queue starts its worker: the local strategy — the queue
	// configures no external endpoint — seats players on the queue's teams.
	require.NoError(t, live.Apply(queuesSnapshot(t, alpha)))
	require.Eventually(t, func() bool { return len(sup.Queues()) == 1 },
		5*time.Second, 10*time.Millisecond,
		"the supervisor must start the worker for the added queue")

	// A player enqueued on the queue is matched and published carrying the
	// team label the queue configures — a solo match with no server, since
	// the queue configures no allocator (design D6).
	p1 := core.Player{ID: "p1", State: core.PlayerWaiting, CreatedAt: time.Now(), QueueID: queueID}
	require.NoError(t, bus.EnqueuePlayer(ctx, queueID, p1))

	var match *core.Match
	var pubErr error
	require.Eventually(t, func() bool {
		match, pubErr = publishedMatch(js, "p1")
		return match != nil
	}, 5*time.Second, 50*time.Millisecond, "the player must be matched and published")
	require.NoError(t, pubErr)
	require.NotNil(t, match)
	assert.Empty(t, match.MatchId, "the local strategy publishes untracked solo matches")
	require.Len(t, match.Teams, 1)
	assert.Equal(t, "solo", match.Teams[0].Label)
	require.Len(t, match.Teams[0].Players, 1)
	assert.Equal(t, "p1", match.Teams[0].Players[0].ID)
	assert.Equal(t, "solo", match.Teams[0].Players[0].TeamLabel)
	assert.Empty(t, match.Server.Name, "allocation disabled: the match publishes without a server")

	// Removing the queue stops the worker: players enqueued afterwards wait
	// unprocessed — nothing consumes the queue, nothing publishes.
	require.NoError(t, live.Apply(queuesSnapshot(t)))
	require.Eventually(t, func() bool { return len(sup.Queues()) == 0 },
		5*time.Second, 10*time.Millisecond,
		"the supervisor must stop the worker for the removed queue")

	p2 := core.Player{ID: "p2", State: core.PlayerWaiting, CreatedAt: time.Now(), QueueID: queueID}
	require.NoError(t, bus.EnqueuePlayer(ctx, queueID, p2))

	// Give the retired queue's former consumer every opportunity to misbehave:
	// a stopped queue must not match players.
	time.Sleep(1500 * time.Millisecond)
	match, pubErr = publishedMatch(js, "p2")
	require.NoError(t, pubErr)
	assert.Nil(t, match, "a stopped queue must not match players")

	// The player still waits on the queue: listed, unseated. (The player
	// stream is never purged on dequeue, so the matched p1 is listed too.)
	players, err := bus.ListQueuedPlayers(ctx, queueID)
	require.NoError(t, err)
	var waiting bool
	for _, p := range players {
		if p.ID == "p2" {
			waiting = true
			assert.Empty(t, p.TeamLabel, "the player waits unseated until a worker seats it")
			break
		}
	}
	assert.True(t, waiting, "the player must still be waiting on the queue")

	// Re-adding the queue restarts its worker: players enqueued now are
	// matched and published again. The wait window is generous: the player
	// enqueued while the queue was retired may still be held by the former
	// consumer's abandoned pull request until its ack-wait expires, and the
	// restarted worker delivers past it (JetStream pull redelivery).
	require.NoError(t, live.Apply(queuesSnapshot(t, alpha)))
	require.Eventually(t, func() bool { return len(sup.Queues()) == 1 },
		5*time.Second, 10*time.Millisecond,
		"the supervisor must restart the worker for the re-added queue")

	p3 := core.Player{ID: "p3", State: core.PlayerWaiting, CreatedAt: time.Now(), QueueID: queueID}
	require.NoError(t, bus.EnqueuePlayer(ctx, queueID, p3))

	match, pubErr = nil, nil
	require.Eventually(t, func() bool {
		match, pubErr = publishedMatch(js, "p3")
		return match != nil
	}, 40*time.Second, 100*time.Millisecond, "the restarted queue must match players")
	require.NoError(t, pubErr)
	require.NotNil(t, match)
	assert.Equal(t, "solo", match.Teams[0].Label)
	assert.Equal(t, "p3", match.Teams[0].Players[0].ID)
}

// TestIntegration_Supervisor_AllocationLoopLifecycle verifies the supervisor
// wires a queue's full two-stage completion flow: a queue configuring an
// external matchmaking endpoint and an allocator gets its worker started on
// the external decider seam and its allocation loop started on the allocator
// seam; the completed tracked match is enqueued for allocation and published
// only once the allocator resolves a server. Removing the queue stops both
// loops together: players enqueued afterwards wait unprocessed — nothing
// matches, allocates, or publishes.
func TestIntegration_Supervisor_AllocationLoopLifecycle(t *testing.T) {
	opts := natsserver.DefaultTestOptions
	opts.Port = -1 // random port to avoid clashes with a locally running NATS
	opts.JetStream = true
	opts.StoreDir = t.TempDir()
	srv := natsserver.RunServer(&opts)
	t.Cleanup(srv.Shutdown)

	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	js, err := jetstream.New(nc)
	require.NoError(t, err)

	// The external matchmaking stub (decider seam): seats every player into
	// one tracked match on the queue's configured team.
	deciderSrv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(deciderSrv, &soloSyncStub{})
	deciderAddr := serveGRPC(t, deciderSrv)

	// The external allocator stub: one endpoint; every match gets its server.
	allocSrv := grpc.NewServer()
	allocatorv1.RegisterServerAllocatorServiceServer(allocSrv,
		external.NewReferenceAllocator(
			allocatorv1.Server{Name: "server-a", Address: "10.0.0.1:7777"},
		))
	allocAddr := serveGRPC(t, allocSrv)

	bus := core.NewNATSBus(js)
	live := registry.NewLive()
	sup := supervisor.New(bus, live)

	// The supervisor's context is cancelled last-registered so it runs first
	// at cleanup: the queue's contexts die, their streams end, and the stub
	// servers' GracefulStop (registered by serveGRPC) then drains cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = sup.Run(ctx) }()

	const queueID = "beta"
	require.NoError(t, live.Apply(queuesSnapshot(t, map[string]any{
		registry.FieldQueueID: queueID,
		registry.FieldTeams: []any{
			map[string]any{
				registry.FieldTeamLabel: "red",
				registry.FieldTeamSize:  float64(1),
			},
		},
		registry.FieldExternalMatchmaking: deciderAddr,
		registry.FieldAllocatorAddr:       allocAddr,
	})))
	require.Eventually(t, func() bool { return len(sup.Queues()) == 1 },
		5*time.Second, 10*time.Millisecond,
		"the supervisor must start the worker and allocation loop for the added queue")

	// The player is resolved through the external decider seam: the tracked
	// solo match completes, flows through the queue's allocation queue, and
	// publishes carrying the allocator's server.
	p3 := core.Player{ID: "p3", State: core.PlayerWaiting, CreatedAt: time.Now(), QueueID: queueID}
	require.NoError(t, bus.EnqueuePlayer(ctx, queueID, p3))

	var match *core.Match
	var pubErr error
	require.Eventually(t, func() bool {
		match, pubErr = publishedMatch(js, "p3")
		return match != nil
	}, 10*time.Second, 50*time.Millisecond, "the completed match must be allocated and published")
	require.NoError(t, pubErr)
	require.NotNil(t, match)
	assert.Equal(t, "server-a", match.Server.Name)
	assert.Equal(t, "10.0.0.1:7777", match.Server.Address)
	require.Len(t, match.Teams, 1)
	assert.Equal(t, "red", match.Teams[0].Label)
	require.Len(t, match.Teams[0].Players, 1)
	assert.Equal(t, "p3", match.Teams[0].Players[0].ID)
	assert.Equal(t, "red", match.Teams[0].Players[0].TeamLabel)

	// Removing the queue stops the worker and the allocation loop together:
	// players enqueued afterwards wait unprocessed — nothing matches,
	// allocates, or publishes.
	require.NoError(t, live.Apply(queuesSnapshot(t)))
	require.Eventually(t, func() bool { return len(sup.Queues()) == 0 },
		5*time.Second, 10*time.Millisecond,
		"the supervisor must stop the queue's worker and allocation loop")

	p4 := core.Player{ID: "p4", State: core.PlayerWaiting, CreatedAt: time.Now(), QueueID: queueID}
	require.NoError(t, bus.EnqueuePlayer(ctx, queueID, p4))

	// Give the retired queue's former consumer every opportunity to misbehave:
	// a stopped queue must not match or allocate players.
	time.Sleep(1500 * time.Millisecond)
	match, pubErr = publishedMatch(js, "p4")
	require.NoError(t, pubErr)
	assert.Nil(t, match, "a stopped queue must not match or allocate players")

	// The player still waits on the queue: listed, unseated.
	players, err := bus.ListQueuedPlayers(ctx, queueID)
	require.NoError(t, err)
	var waiting bool
	for _, p := range players {
		if p.ID == "p4" {
			waiting = true
			assert.Empty(t, p.TeamLabel, "the player waits unseated until a worker seats it")
			break
		}
	}
	assert.True(t, waiting, "the player must still be waiting on the queue")
}

// TestIntegration_Supervisor_QueueRetirement verifies the full queue-retirement
// sequence end to end against the real stack (design D6): retiring a queue
// rejects enrollment for it, signals MatchDissolved to the players still
// waiting and removes them from the queue — informed, not stranded on a
// stream that will never deliver — while a match in progress (mid-allocation
// at retirement) continues through completion and publishes rather than being
// abandoned. It runs hermetically over an embedded NATS server so it needs no
// deployed environment.
func TestIntegration_Supervisor_QueueRetirement(t *testing.T) {
	opts := natsserver.DefaultTestOptions
	opts.Port = -1 // random port to avoid clashes with a locally running NATS
	opts.JetStream = true
	opts.StoreDir = t.TempDir()
	srv := natsserver.RunServer(&opts)
	t.Cleanup(srv.Shutdown)

	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)

	js, err := jetstream.New(nc)
	require.NoError(t, err)

	bus := core.NewNATSBus(js)
	matchmaker := core.NewMatchmaker(stubPlayerStore{}, bus)
	live := registry.NewLive()
	sup := supervisor.New(bus, live)

	// The external matchmaking stub for the wait-phase queue (retire-alpha):
	// every submission fails, so enrolled players are never seated and remain
	// waiters no matter the dequeue timing — making the retirement's waiter
	// signal deterministic.
	failDeciderSrv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(failDeciderSrv, &failingSyncStub{})
	failDeciderAddr := serveGRPC(t, failDeciderSrv)

	// The external matchmaking stub for the in-progress-phase queue
	// (retire-beta): seats players into one tracked match on the queue's team.
	soloDeciderSrv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(soloDeciderSrv, &soloSyncStub{})
	soloDeciderAddr := serveGRPC(t, soloDeciderSrv)

	// The external allocator stub for retire-beta: holds each allocation until
	// released, so the test can retire the queue mid-allocation and release
	// afterwards.
	allocStub := &blockingAllocatorStub{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		server:  allocatorv1.Server{Name: "server-a", Address: "10.0.0.1:7777"},
	}
	allocSrv := grpc.NewServer()
	allocatorv1.RegisterServerAllocatorServiceServer(allocSrv, allocStub)
	allocAddr := serveGRPC(t, allocSrv)

	// Serve the real matchmaking service over bufconn for enrollment.
	matchSrv := grpc.NewServer()
	matchmakingv1.RegisterMatchmakingServiceServer(matchSrv, grpcsvc.NewMatchmakingService(matchmaker, bus, live))
	lis := bufconn.Listen(1024 * 1024)
	go func() { _ = matchSrv.Serve(lis) }()
	t.Cleanup(matchSrv.GracefulStop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	cli := matchmakingv1.NewMatchmakingServiceClient(conn)

	// The supervisor's context is registered last so it runs first at cleanup:
	// the queue contexts die, their streams end, and the stub servers'
	// GracefulStop (registered above) then drains cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = sup.Run(ctx) }()

	// --- Phase 1: waiters are signalled; enrollment for the queue is rejected. ---

	const alphaID = "retire-alpha"
	require.NoError(t, live.Apply(queuesSnapshot(t, map[string]any{
		registry.FieldQueueID: alphaID,
		registry.FieldTeams: []any{
			map[string]any{
				registry.FieldTeamLabel: "red",
				registry.FieldTeamSize:  float64(2),
			},
		},
		registry.FieldExternalMatchmaking: failDeciderAddr,
	})))
	require.Eventually(t, func() bool { return len(sup.Queues()) == 1 },
		5*time.Second, 10*time.Millisecond,
		"the supervisor must start the worker for the added queue")

	// Enroll a waiter on the queue through the real enrollment path.
	waiterCtx, waiterCancel := context.WithTimeout(playerContext("retire-waiter"), 5*time.Second)
	defer waiterCancel()
	waiterStream, err := cli.RequestMatch(waiterCtx, &matchmakingv1.RequestMatchRequest{
		QueueId: alphaID,
	})
	require.NoError(t, err)
	awaiting, err := waiterStream.Recv()
	require.NoError(t, err)
	require.NotNil(t, awaiting.GetAwaitingMatch(), "the enrollment must open with an awaiting-match signal")

	// Retire the queue: the waiting player is signalled dissolved and removed,
	// not stranded on a stream that will never deliver.
	require.NoError(t, live.Apply(queuesSnapshot(t)))
	require.Eventually(t, func() bool { return len(sup.Queues()) == 0 },
		5*time.Second, 10*time.Millisecond,
		"the supervisor must stop the worker for the removed queue")

	var dissolved *core.Match
	require.Eventually(t, func() bool {
		dissolved, _ = publishedDissolved(js, "retire-waiter")
		return dissolved != nil
	}, 10*time.Second, 50*time.Millisecond, "the waiting player must be signalled dissolved")
	require.NotNil(t, dissolved)
	// The queue had no match to dissolve: the signal names the player that
	// never was matched, alone on a team-less seat.
	require.Len(t, dissolved.Teams, 1)
	require.Len(t, dissolved.Teams[0].Players, 1)
	assert.Equal(t, "retire-waiter", dissolved.Teams[0].Players[0].ID)

	// Enrollment for the removed queue is rejected: INVALID_ARGUMENT, nothing
	// enqueued.
	rejectCtx, rejectCancel := context.WithTimeout(playerContext("retire-rejected"), 5*time.Second)
	defer rejectCancel()
	rejectStream, err := cli.RequestMatch(rejectCtx, &matchmakingv1.RequestMatchRequest{
		QueueId: alphaID,
	})
	require.NoError(t, err)
	_, err = rejectStream.Recv()
	require.Error(t, err)
	s, _ := status.FromError(err)
	assert.Equal(t, codes.InvalidArgument, s.Code(), "enrollment for a removed queue must be rejected")

	// --- Phase 2: a match in progress still publishes. ---

	const betaID = "retire-beta"
	require.NoError(t, live.Apply(queuesSnapshot(t, map[string]any{
		registry.FieldQueueID: betaID,
		registry.FieldTeams: []any{
			map[string]any{
				registry.FieldTeamLabel: "red",
				registry.FieldTeamSize:  float64(2),
			},
		},
		registry.FieldExternalMatchmaking: soloDeciderAddr,
		registry.FieldAllocatorAddr:       allocAddr,
	})))
	require.Eventually(t, func() bool { return len(sup.Queues()) == 1 },
		5*time.Second, 10*time.Millisecond,
		"the supervisor must start the worker and allocation loop for the added queue")

	// Two players fill the queue's two-seat team; the completed match flows to
	// the allocation queue, and the allocator holds the call.
	p1 := core.Player{ID: "retire-p1", State: core.PlayerWaiting, CreatedAt: time.Now(), QueueID: betaID}
	require.NoError(t, bus.EnqueuePlayer(ctx, betaID, p1))
	p2 := core.Player{ID: "retire-p2", State: core.PlayerWaiting, CreatedAt: time.Now(), QueueID: betaID}
	require.NoError(t, bus.EnqueuePlayer(ctx, betaID, p2))

	// Wait until the match is complete and the allocator is holding the call:
	// retirement now lands mid-allocation.
	select {
	case <-allocStub.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the completed match must reach the allocation call")
	}

	// Retire the queue mid-allocation, then release the allocator: the match
	// in progress continues through completion and publishes rather than being
	// abandoned (design D6).
	require.NoError(t, live.Apply(queuesSnapshot(t)))
	require.Eventually(t, func() bool { return len(sup.Queues()) == 0 },
		5*time.Second, 10*time.Millisecond,
		"the supervisor must stop the worker and allocation loop for the removed queue")
	close(allocStub.release)

	var match *core.Match
	require.Eventually(t, func() bool {
		match, _ = publishedMatch(js, "retire-p1")
		return match != nil
	}, 10*time.Second, 50*time.Millisecond, "the in-progress match must still publish")
	require.NotNil(t, match)
	assert.Equal(t, "server-a", match.Server.Name)
	assert.Equal(t, "10.0.0.1:7777", match.Server.Address)
	require.Len(t, match.Teams, 1)
	assert.Equal(t, "red", match.Teams[0].Label)
	require.Len(t, match.Teams[0].Players, 2)
	assert.Equal(t, "retire-p1", match.Teams[0].Players[0].ID)
	assert.Equal(t, "retire-p2", match.Teams[0].Players[1].ID)

	// The seated players are excluded from the retirement's waiter signal:
	// they are matched (published above), not waiting, so no dissolution is
	// signalled for them.
	dissolved, _ = publishedDissolved(js, "retire-p1")
	assert.Nil(t, dissolved, "a seated player must not be signalled dissolved")
}
