package test

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	matchmakingv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/grpcsvc"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/purplepudding/bricks/matchmaking/internal/supervisor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// TestIntegration_DefaultQueueSeed_EnrollAndMatch verifies the seeded default
// queue end to end against the real stack: the deployment seed — the exact
// settings snapshot the seeding tool writes (design D10) — applied to the
// live registry, the supervisor's worker for the default queue, and clients
// that send no queue id, the pre-change client shape. The enrollments land on
// the default queue and the clients match exactly as before the multi-queue
// change: with no external matchmaking configured, the queue's worker uses the
// local strategy, which seats each player into a solo match — the worker's
// original publish behavior the seed preserves — on the queue's single team,
// published with team labels and without a server. The enrollment flow's
// existing stream behavior is preserved. It runs hermetically over an embedded
// NATS server so it needs no deployed environment.
func TestIntegration_DefaultQueueSeed_EnrollAndMatch(t *testing.T) {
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

	// The deployment seed: the exact settings snapshot the seeding tool
	// writes, applied to the live registry the way the supervisor's source
	// would apply it.
	live := registry.NewLive()
	require.NoError(t, live.Apply(registry.SeedSnapshot()))

	sup := supervisor.New(bus, live)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = sup.Run(ctx) }()

	// The seeded registry starts the default queue's worker.
	require.Eventually(t, func() bool { return len(sup.Queues()) == 1 },
		5*time.Second, 10*time.Millisecond,
		"the seeded registry must start the default queue's worker")

	// Serve the real matchmaking service over bufconn.
	server := grpc.NewServer()
	matchmakingv1.RegisterMatchmakingServiceServer(server, grpcsvc.NewMatchmakingService(matchmaker, bus, live))

	lis := bufconn.Listen(1024 * 1024)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.GracefulStop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	cli := matchmakingv1.NewMatchmakingServiceClient(conn)

	// Two players enroll, sending no queue id — the pre-change client shape.
	// The enrollment flow is preserved: each stream opens with the awaiting
	// signal and closes after the stub subscription's zero-value event, the
	// existing behavior a pre-change client saw.
	const (
		player1 = "default-p1"
		player2 = "default-p2"
	)

	ctx1, cancel1 := context.WithTimeout(playerContext(player1), 5*time.Second)
	defer cancel1()
	stream1, err := cli.RequestMatch(ctx1, &matchmakingv1.RequestMatchRequest{})
	require.NoError(t, err)

	resp, err := stream1.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp.GetAwaitingMatch(), "the enrollment must open with an awaiting-match signal")

	ctx2, cancel2 := context.WithTimeout(playerContext(player2), 5*time.Second)
	defer cancel2()
	stream2, err := cli.RequestMatch(ctx2, &matchmakingv1.RequestMatchRequest{})
	require.NoError(t, err)

	resp, err = stream2.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp.GetAwaitingMatch())

	// The stub subscription ends without delivering: the zero-value event
	// sends the empty result and closes the stream — unchanged enrollment
	// flow behavior.
	_, err = stream1.Recv()
	require.NoError(t, err)
	_, err = stream1.Recv()
	assert.ErrorIs(t, err, io.EOF, "the enrollment stream closes after the stub event")

	// Each client matches exactly as before: the seeded queue configures no
	// external matchmaking, so its worker uses the local strategy, which seats
	// every player into a solo match — the worker's original publish behavior
	// the seed preserves (design D10) — on the queue's single team, published
	// with the team label and without a server (allocation disabled). Both
	// no-queue-id clients are matched.
	match1 := awaitPublishedMatch(t, js, player1)
	assert.Empty(t, match1.MatchId, "the local strategy publishes untracked matches")
	require.Len(t, match1.Teams, 1, "the seeded queue has a single team")
	assert.Equal(t, "all", match1.Teams[0].Label)
	require.Len(t, match1.Teams[0].Players, 1,
		"the local strategy seats each client into a solo match, as before")
	assert.Equal(t, player1, match1.Teams[0].Players[0].ID)
	assert.Equal(t, "all", match1.Teams[0].Players[0].TeamLabel,
		"every MatchFound player carries its team label")
	assert.Empty(t, match1.Server.Name, "allocation disabled: the match publishes without a server")

	match2 := awaitPublishedMatch(t, js, player2)
	require.Len(t, match2.Teams, 1, "the second client is matched too")
	require.Len(t, match2.Teams[0].Players, 1)
	assert.Equal(t, player2, match2.Teams[0].Players[0].ID)
	assert.Equal(t, "all", match2.Teams[0].Players[0].TeamLabel)

	// Both clients enrolled on the default queue: the queue's stream holds
	// their enrollment records, scoped to the default queue the empty queue
	// id resolved to. The stream is not purged as the worker dequeues, so both
	// remain listed.
	readCtx, readCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer readCancel()
	players, err := bus.ListQueuedPlayers(readCtx, registry.DefaultQueueID)
	require.NoError(t, err)
	require.Len(t, players, 2, "both clients must be on the default queue")
	ids := make([]string, 0, len(players))
	for _, p := range players {
		assert.Equal(t, registry.DefaultQueueID, p.QueueID)
		ids = append(ids, p.ID)
	}
	assert.ElementsMatch(t, []string{player1, player2}, ids,
		"the two enrolled clients are the ones listed on the default queue")
}

// awaitPublishedMatch waits for the player's match to publish on the match
// stream and returns it. publishedMatch (supervisor_test.go) reads through a
// fresh ephemeral consumer and asserts nothing — it is meant to be called from
// a polling goroutine — so the wait and the fatal assertions live here.
func awaitPublishedMatch(t *testing.T, js jetstream.JetStream, playerID string) *core.Match {
	t.Helper()

	var match *core.Match
	var pubErr error
	require.Eventually(t, func() bool {
		match, pubErr = publishedMatch(js, playerID)
		return match != nil
	}, 5*time.Second, 50*time.Millisecond, "the player must be matched and published")
	require.NoError(t, pubErr)
	require.NotNil(t, match)
	return match
}
