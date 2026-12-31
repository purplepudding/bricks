package test

import (
	"context"
	"errors"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"
)

// stubPlayerStore satisfies core.PlayerStore for enrollment tests: enrollment
// never touches the store — the queue record is the player's persisted state —
// so every operation is an unreachable stub.
type stubPlayerStore struct{}

func (stubPlayerStore) NextCandidate(context.Context) (core.Player, error) {
	return core.Player{}, errors.New("stub store serves no candidates")
}

func (stubPlayerStore) MatchWithParameters(context.Context, core.Player, core.QueryParameters) (core.Match, error) {
	return core.Match{}, errors.New("stub store composes no matches")
}

// seedRegistry applies a settings snapshot configuring the given queues, each
// with a single two-seat team, so the live registry is populated the way a
// seeded deployment's would be (design D10).
func seedRegistry(t *testing.T, live *registry.Live, queueIDs ...string) {
	t.Helper()

	queues := make([]any, 0, len(queueIDs))
	for _, queueID := range queueIDs {
		queues = append(queues, map[string]any{
			registry.FieldQueueID: queueID,
			registry.FieldTeams: []any{
				map[string]any{
					registry.FieldTeamLabel: "red",
					registry.FieldTeamSize:  float64(2),
				},
			},
		})
	}

	list, err := structpb.NewList(queues)
	require.NoError(t, err)

	require.NoError(t, live.Apply(map[string]*structpb.Value{
		registry.SettingsKey: {
			Kind: &structpb.Value_ListValue{ListValue: list},
		},
	}))
}

// TestIntegration_RequestMatch_NamedQueueEnrollment verifies the enrollment
// path end to end against the real stack: the gRPC service validates the queue
// against the live registry and enrolls the player — blob included — onto that
// queue's JetStream stream, and only onto it. It runs hermetically over an
// embedded NATS server so it needs no deployed environment.
func TestIntegration_RequestMatch_NamedQueueEnrollment(t *testing.T) {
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
	seedRegistry(t, live, registry.DefaultQueueID, "integration-queue")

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

	const (
		playerID = "player-named-queue"
		blob     = "opaque-enrollment-blob"
	)

	ctx, cancel := context.WithTimeout(playerContext(playerID), 5*time.Second)
	defer cancel()

	// Enroll on the named queue, carrying the opaque blob.
	stream, err := cli.RequestMatch(ctx, &matchmakingv1.RequestMatchRequest{
		QueueId:      "integration-queue",
		ExternalData: []byte(blob),
	})
	require.NoError(t, err)

	resp, err := stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp.GetAwaitingMatch(), "the enrollment must open with an awaiting-match signal")

	// The record lands on the named queue's stream — the queue-scoped subject
	// a worker for that queue consumes — carrying identity, queue, waiting
	// state, and the blob untouched.
	readCtx, readCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer readCancel()

	players, err := bus.ListQueuedPlayers(readCtx, "integration-queue")
	require.NoError(t, err)
	require.Len(t, players, 1, "exactly the enrolled player must be on the named queue")

	p := players[0]
	assert.Equal(t, playerID, p.ID)
	assert.Equal(t, "integration-queue", p.QueueID)
	assert.Equal(t, core.PlayerWaiting, p.State)
	assert.Equal(t, []byte(blob), p.ExternalData)
	assert.Empty(t, p.TeamLabel, "the player waits unseated until the worker places it")

	// The record did not land on another queue's subject: the default queue's
	// stream holds nothing.
	defaultPlayers, err := bus.ListQueuedPlayers(readCtx, registry.DefaultQueueID)
	require.NoError(t, err)
	assert.Empty(t, defaultPlayers, "enrollment on a named queue must not spill onto the default queue")

	// The live registry is consulted on the real stack: a queue id absent from
	// it is rejected with INVALID_ARGUMENT and nothing is enqueued.
	rejectCtx, rejectCancel := context.WithTimeout(playerContext(playerID), 5*time.Second)
	defer rejectCancel()

	rejectStream, err := cli.RequestMatch(rejectCtx, &matchmakingv1.RequestMatchRequest{
		QueueId: "no-such-queue",
	})
	require.NoError(t, err)

	_, err = rejectStream.Recv()
	require.Error(t, err)
	s, _ := status.FromError(err)
	assert.Equal(t, codes.InvalidArgument, s.Code())

	// The rejected enrollment left no record behind.
	players, err = bus.ListQueuedPlayers(readCtx, "no-such-queue")
	require.NoError(t, err)
	assert.Empty(t, players, "a rejected enrollment must not enqueue a player")
}
