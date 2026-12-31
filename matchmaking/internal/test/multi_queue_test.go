package test

import (
	"context"
	"io"
	"net"
	"slices"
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
)

// recordingSyncStub is the external matchmaking stub for the duo queue: it
// records every submission's player info — the enrollment blob included —
// and seats the player into the queue's one tracked match on its configured
// team, so the queue's two-seat team fills and the match completes on the
// second player. The test flips it to fail mode after the passthrough phase:
// every submission then fails with Unavailable, so players enrolled
// afterwards are never seated and remain waiters no matter the dequeue
// timing — the same trick the queue-retirement test's failing stub uses,
// making the retirement's waiter signal deterministic.
type recordingSyncStub struct {
	externalv1.UnimplementedExternalMatchmakingSyncedPoolServiceServer

	mu       sync.Mutex
	received []*externalv1.PlayerInfo
	fail     bool
}

func (s *recordingSyncStub) SubmitPlayer(_ context.Context, req *externalv1.SubmitPlayerRequest) (*externalv1.SubmitPlayerResponse, error) {
	s.mu.Lock()
	if s.fail {
		s.mu.Unlock()
		return nil, status.Error(codes.Unavailable, "external matchmaking is unavailable")
	}
	s.received = append(s.received, req.GetPlayer())
	s.mu.Unlock()
	return &externalv1.SubmitPlayerResponse{
		Update: &externalv1.ProposedMatchUpdate{
			MatchId: "duo-match",
			Placements: []*externalv1.PlayerPlacement{
				{PlayerId: req.GetPlayer().GetId(), TeamLabel: "red"},
			},
		},
	}, nil
}

func (s *recordingSyncStub) SyncPool(stream grpc.ClientStreamingServer[externalv1.SyncPoolRequest, externalv1.SyncPoolResponse]) error {
	for {
		if _, err := stream.Recv(); err != nil {
			if err == io.EOF {
				return stream.SendAndClose(&externalv1.SyncPoolResponse{})
			}
			return err
		}
	}
}

// failMode flips every subsequent submission to fail with Unavailable.
func (s *recordingSyncStub) failMode() {
	s.mu.Lock()
	s.fail = true
	s.mu.Unlock()
}

// receivedPlayers returns the player infos the stub has received, in
// submission order.
func (s *recordingSyncStub) receivedPlayers() []*externalv1.PlayerInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.received)
}

// recordingAllocatorStub is the external allocator stub for the duo queue:
// it records every allocation request — the seated players carry their
// enrollment blobs — and hands every match the same server.
type recordingAllocatorStub struct {
	allocatorv1.UnimplementedServerAllocatorServiceServer

	mu       sync.Mutex
	requests []*allocatorv1.AllocateServerRequest

	server allocatorv1.Server
}

func (s *recordingAllocatorStub) AllocateServer(_ context.Context, req *allocatorv1.AllocateServerRequest) (*allocatorv1.AllocateServerResponse, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	return &allocatorv1.AllocateServerResponse{
		MatchId: req.GetMatchId(),
		Server:  &s.server,
	}, nil
}

// recordedRequests returns the allocation requests the stub has received.
func (s *recordingAllocatorStub) recordedRequests() []*allocatorv1.AllocateServerRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// TestIntegration_TwoQueue_EndToEnd verifies the multi-queue end-to-end story
// against the real stack: two queues with different team configurations run
// side by side under the supervisor — one queue on the external matchmaking
// and allocation seams, one on the local strategy. Players enroll on both
// through the real enrollment path carrying opaque blobs; the external queue's
// two-seat team match completes, flows through allocation, and publishes with
// team labels and the allocated server; the local queue's players match into
// solo matches on its team. The enrollment blobs reach the mock external
// services untouched — on the decider's submissions and on the allocator's
// seated players. Retiring the external queue mid-wait signals its waiters
// dissolved and rejects new enrollment for it, while the other queue keeps
// serving. It runs hermetically over an embedded NATS server so it needs no
// deployed environment.
func TestIntegration_TwoQueue_EndToEnd(t *testing.T) {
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

	// The external matchmaking stub (decider seam) for the duo queue.
	deciderStub := &recordingSyncStub{}
	deciderSrv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(deciderSrv, deciderStub)
	deciderAddr := serveGRPC(t, deciderSrv)

	// The external allocator stub for the duo queue: hands every match
	// "server-duo".
	allocStub := &recordingAllocatorStub{
		server: allocatorv1.Server{Name: "server-duo", Address: "10.2.0.1:7777"},
	}
	allocSrv := grpc.NewServer()
	allocatorv1.RegisterServerAllocatorServiceServer(allocSrv, allocStub)
	allocAddr := serveGRPC(t, allocSrv)

	bus := core.NewNATSBus(js)
	matchmaker := core.NewMatchmaker(stubPlayerStore{}, bus)
	live := registry.NewLive()
	sup := supervisor.New(bus, live)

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

	// Two queues with different team configurations: the duo queue runs on
	// the external seams with a two-seat team; the solo queue runs on the
	// local strategy with a one-seat team and configures no allocator.
	soloQueue := map[string]any{
		registry.FieldQueueID: "solo",
		registry.FieldTeams: []any{
			map[string]any{
				registry.FieldTeamLabel: "blue",
				registry.FieldTeamSize:  float64(1),
			},
		},
	}
	require.NoError(t, live.Apply(queuesSnapshot(t, map[string]any{
		registry.FieldQueueID:             "duo",
		registry.FieldTeams:               []any{map[string]any{registry.FieldTeamLabel: "red", registry.FieldTeamSize: float64(2)}},
		registry.FieldExternalMatchmaking: deciderAddr,
		registry.FieldAllocatorAddr:       allocAddr,
	}, soloQueue)))
	require.Eventually(t, func() bool { return len(sup.Queues()) == 2 },
		5*time.Second, 10*time.Millisecond,
		"the supervisor must start both queues' workers")

	// --- Phase 1: players enroll on both queues; the blobs reach the mock
	// external services; the matches publish with team labels. ---

	const (
		duoBlob1 = "duo-p1-blob"
		duoBlob2 = "duo-p2-blob"
		soloBlob = "solo-p3-blob"
	)

	// Two players enroll on the duo queue, carrying their opaque blobs.
	p1Ctx, p1Cancel := context.WithTimeout(playerContext("duo-p1"), 5*time.Second)
	defer p1Cancel()
	p1Stream, err := cli.RequestMatch(p1Ctx, &matchmakingv1.RequestMatchRequest{
		QueueId:      "duo",
		ExternalData: []byte(duoBlob1),
	})
	require.NoError(t, err)
	resp, err := p1Stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp.GetAwaitingMatch(), "the enrollment must open with an awaiting-match signal")

	p2Ctx, p2Cancel := context.WithTimeout(playerContext("duo-p2"), 5*time.Second)
	defer p2Cancel()
	p2Stream, err := cli.RequestMatch(p2Ctx, &matchmakingv1.RequestMatchRequest{
		QueueId:      "duo",
		ExternalData: []byte(duoBlob2),
	})
	require.NoError(t, err)
	resp, err = p2Stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp.GetAwaitingMatch())

	// A player enrolls on the solo queue, carrying its blob.
	p3Ctx, p3Cancel := context.WithTimeout(playerContext("solo-p3"), 5*time.Second)
	defer p3Cancel()
	p3Stream, err := cli.RequestMatch(p3Ctx, &matchmakingv1.RequestMatchRequest{
		QueueId:      "solo",
		ExternalData: []byte(soloBlob),
	})
	require.NoError(t, err)
	resp, err = p3Stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp.GetAwaitingMatch())

	// The duo queue's match: the two-seat team fills, the tracked match
	// completes, flows through the queue's allocation loop, and publishes
	// carrying the allocated server — every player entry carries the team
	// label it sits on.
	match1 := awaitPublishedMatch(t, js, "duo-p1")
	assert.Equal(t, "duo-match", match1.MatchId)
	require.Len(t, match1.Teams, 1)
	assert.Equal(t, "red", match1.Teams[0].Label)
	require.Len(t, match1.Teams[0].Players, 2)
	ids := make([]string, 0, len(match1.Teams[0].Players))
	for _, p := range match1.Teams[0].Players {
		assert.Equal(t, "red", p.TeamLabel, "every MatchFound player carries its team label")
		ids = append(ids, p.ID)
	}
	assert.ElementsMatch(t, []string{"duo-p1", "duo-p2"}, ids)
	assert.Equal(t, "server-duo", match1.Server.Name)
	assert.Equal(t, "10.2.0.1:7777", match1.Server.Address)

	// Every seated player receives the match on its own subject.
	match2 := awaitPublishedMatch(t, js, "duo-p2")
	assert.Equal(t, match1.MatchId, match2.MatchId)

	// The enrollment blobs reached the external matchmaking mock: the
	// decider's submissions carried each player's blob untouched.
	received := deciderStub.receivedPlayers()
	require.Len(t, received, 2)
	byID := make(map[string][]byte, len(received))
	for _, p := range received {
		byID[p.GetId()] = p.GetExternalData()
	}
	assert.Equal(t, map[string][]byte{"duo-p1": []byte(duoBlob1), "duo-p2": []byte(duoBlob2)}, byID)

	// The blobs reached the external allocator mock: the allocation request
	// carried the seated players with their blobs untouched.
	var allocReq *allocatorv1.AllocateServerRequest
	for _, req := range allocStub.recordedRequests() {
		if req.GetMatchId() == "duo-match" {
			allocReq = req
			break
		}
	}
	require.NotNil(t, allocReq, "the completed match must reach allocation")
	seated := make(map[string][]byte, len(allocReq.GetPlayers()))
	for _, p := range allocReq.GetPlayers() {
		seated[p.GetId()] = p.GetExternalData()
	}
	assert.Equal(t, map[string][]byte{"duo-p1": []byte(duoBlob1), "duo-p2": []byte(duoBlob2)}, seated)

	// The solo queue's player matches exactly as the local strategy seats:
	// a solo match on the queue's one-seat team, published with its team
	// label and without a server (the queue configures no allocator).
	match3 := awaitPublishedMatch(t, js, "solo-p3")
	assert.Empty(t, match3.MatchId, "the local strategy publishes untracked solo matches")
	require.Len(t, match3.Teams, 1)
	assert.Equal(t, "blue", match3.Teams[0].Label)
	require.Len(t, match3.Teams[0].Players, 1)
	assert.Equal(t, "solo-p3", match3.Teams[0].Players[0].ID)
	assert.Equal(t, "blue", match3.Teams[0].Players[0].TeamLabel)
	assert.Empty(t, match3.Server.Name, "allocation disabled: the match publishes without a server")

	// The solo queue's record carries the enrollment blob: with no external
	// seam, the blob rides the queue record untouched.
	readCtx, readCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer readCancel()
	soloPlayers, err := bus.ListQueuedPlayers(readCtx, "solo")
	require.NoError(t, err)
	require.Len(t, soloPlayers, 1)
	assert.Equal(t, []byte(soloBlob), soloPlayers[0].ExternalData)

	// --- Phase 2: retire the duo queue mid-wait; its waiters are signalled
	// dissolved, new enrollment is rejected, and the other queue keeps
	// serving. ---

	// The decider stub flips to fail mode: players enrolled afterwards are
	// never seated and remain waiters no matter the dequeue timing.
	deciderStub.failMode()

	// A player enrolls on the duo queue and waits.
	p4Ctx, p4Cancel := context.WithTimeout(playerContext("duo-p4"), 5*time.Second)
	defer p4Cancel()
	p4Stream, err := cli.RequestMatch(p4Ctx, &matchmakingv1.RequestMatchRequest{
		QueueId: "duo",
	})
	require.NoError(t, err)
	resp, err = p4Stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp.GetAwaitingMatch())

	// Retire the duo queue: the waiting player is signalled dissolved and
	// removed — informed, not stranded on a queue that no longer exists.
	require.NoError(t, live.Apply(queuesSnapshot(t, soloQueue)))
	require.Eventually(t, func() bool { return len(sup.Queues()) == 1 },
		5*time.Second, 10*time.Millisecond,
		"the supervisor must stop the retired queue's worker")

	var dissolved *core.Match
	require.Eventually(t, func() bool {
		dissolved, _ = publishedDissolved(js, "duo-p4")
		return dissolved != nil
	}, 10*time.Second, 50*time.Millisecond, "the waiting player must be signalled dissolved")
	require.NotNil(t, dissolved)
	// The queue had no match to dissolve for the player: the signal names
	// the player that never was matched, alone on a team-less seat.
	require.Len(t, dissolved.Teams, 1)
	require.Len(t, dissolved.Teams[0].Players, 1)
	assert.Equal(t, "duo-p4", dissolved.Teams[0].Players[0].ID)

	// Enrollment for the removed queue is rejected: INVALID_ARGUMENT.
	rejectCtx, rejectCancel := context.WithTimeout(playerContext("duo-rejected"), 5*time.Second)
	defer rejectCancel()
	rejectStream, err := cli.RequestMatch(rejectCtx, &matchmakingv1.RequestMatchRequest{
		QueueId: "duo",
	})
	require.NoError(t, err)
	_, err = rejectStream.Recv()
	require.Error(t, err)
	s, _ := status.FromError(err)
	assert.Equal(t, codes.InvalidArgument, s.Code(), "enrollment for a removed queue must be rejected")

	// Retirement is queue-scoped: the solo queue keeps serving its players.
	p5Ctx, p5Cancel := context.WithTimeout(playerContext("solo-p5"), 5*time.Second)
	defer p5Cancel()
	p5Stream, err := cli.RequestMatch(p5Ctx, &matchmakingv1.RequestMatchRequest{
		QueueId: "solo",
	})
	require.NoError(t, err)
	resp, err = p5Stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp.GetAwaitingMatch())

	match5 := awaitPublishedMatch(t, js, "solo-p5")
	assert.Empty(t, match5.MatchId)
	require.Len(t, match5.Teams, 1)
	assert.Equal(t, "blue", match5.Teams[0].Label)
	require.Len(t, match5.Teams[0].Players, 1)
	assert.Equal(t, "solo-p5", match5.Teams[0].Players[0].ID)
}
