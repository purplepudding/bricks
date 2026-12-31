package allocator

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	allocatorv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/allocator"
	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/external"
	"github.com/purplepudding/bricks/matchmaking/internal/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// ---------------------------------------------------------------------------
// End-to-end scenarios: the two-stage match-completion flow over the shipped
// seams. The matchmaking worker (allocation enabled) resolves matches through
// the external decider seam over bufconn, completed matches are queued for
// allocation, and the allocator worker allocates through the external
// allocator seam over bufconn and publishes the result.
//
// The per-player subscription path is a stub in the production NATS bus (it
// limits how far the flow runs outside fakes), so the scenario bus implements
// the bus itself with real queue/subscription semantics: everything else —
// the guardrail, the queue-scoped bus calls, the allocation queue hand-off,
// the allocator client seam, retry/dissolution, and the publish path — runs
// the shipped code.
// ---------------------------------------------------------------------------

const (
	scenarioMatchSize = 2
	// scenarioQueueID is the queue both scenario workers serve; the scenario
	// bus is single-queue and ignores the id on its calls.
	scenarioQueueID = "scenario"
)

// scenarioBus is an in-memory MatchmakingBus with real queue semantics for
// the scenario: a FIFO players queue, a FIFO allocation queue, per-player
// subscriptions receiving published matches and dissolution signals, and an
// enqueue log for dissolution re-enqueue assertions.
type scenarioBus struct {
	mu      sync.Mutex
	cond    *sync.Cond // players queue
	players []core.Player

	allocMu       sync.Mutex
	allocCond     *sync.Cond // allocation queue
	allocs        []core.Match
	allocDequeues int

	subs      map[string]chan core.MatchEvent
	subMu     sync.Mutex
	published chan core.Match
	dissolved chan core.Match
	enqueued  []core.Player
	enqueueMu sync.Mutex
}

var _ core.MatchmakingBus = (*scenarioBus)(nil)

func newScenarioBus() *scenarioBus {
	b := &scenarioBus{
		subs:      make(map[string]chan core.MatchEvent),
		published: make(chan core.Match, 8),
		dissolved: make(chan core.Match, 8),
	}
	b.cond = sync.NewCond(&b.mu)
	b.allocCond = sync.NewCond(&b.allocMu)
	return b
}

func (b *scenarioBus) EnqueuePlayer(_ context.Context, _ string, player core.Player) error {
	b.enqueueMu.Lock()
	b.enqueued = append(b.enqueued, player)
	b.enqueueMu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.players = append(b.players, player)
	b.cond.Signal()
	return nil
}

func (b *scenarioBus) DequeuePlayer(ctx context.Context, _ string) (core.Player, error) {
	// Wake waiters when the context is cancelled.
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			b.mu.Lock()
			b.cond.Broadcast()
			b.mu.Unlock()
		case <-stopped:
		}
	}()

	b.mu.Lock()
	defer b.mu.Unlock()
	for len(b.players) == 0 {
		if ctx.Err() != nil {
			return core.Player{}, ctx.Err()
		}
		b.cond.Wait()
	}
	p := b.players[0]
	b.players = b.players[1:]
	return p, nil
}

func (b *scenarioBus) PublishMatch(_ context.Context, match core.Match) error {
	b.published <- match
	b.deliver(match, core.MatchEvent{Match: match})
	return nil
}

func (b *scenarioBus) PublishMatchDissolved(_ context.Context, match core.Match) error {
	b.dissolved <- match
	b.deliver(match, core.MatchEvent{Dissolved: true, Match: match})
	return nil
}

// deliver sends an event to every seated player's subscription without
// blocking: subscriptions are buffered and a full one is dropped (scenarios
// never overflow them).
func (b *scenarioBus) deliver(_ core.Match, event core.MatchEvent) {
	b.subMu.Lock()
	subs := make([]chan core.MatchEvent, 0, len(b.subs))
	for _, ch := range b.subs {
		subs = append(subs, ch)
	}
	b.subMu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- event:
		default:
		}
	}
}

func (b *scenarioBus) SubscribeMatch(_ context.Context, playerID string) (<-chan core.MatchEvent, error) {
	b.subMu.Lock()
	defer b.subMu.Unlock()
	if ch, ok := b.subs[playerID]; ok {
		return ch, nil
	}
	ch := make(chan core.MatchEvent, 4)
	b.subs[playerID] = ch
	return ch, nil
}

func (b *scenarioBus) EnqueueMatchAwaitingAllocation(_ context.Context, _ string, match core.Match) error {
	b.allocMu.Lock()
	defer b.allocMu.Unlock()
	b.allocs = append(b.allocs, match)
	b.allocCond.Signal()
	return nil
}

func (b *scenarioBus) DequeueMatchAwaitingAllocation(ctx context.Context, _ string) (core.Match, error) {
	// Wake waiters when the context is cancelled.
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			b.allocMu.Lock()
			b.allocCond.Broadcast()
			b.allocMu.Unlock()
		case <-stopped:
		}
	}()

	b.allocMu.Lock()
	defer b.allocMu.Unlock()
	for len(b.allocs) == 0 {
		if ctx.Err() != nil {
			return core.Match{}, ctx.Err()
		}
		b.allocCond.Wait()
	}
	m := b.allocs[0]
	b.allocs = b.allocs[1:]
	b.allocDequeues++
	return m, nil
}

func (b *scenarioBus) RemovePlayer(_ context.Context, _, playerID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, p := range b.players {
		if p.ID == playerID {
			b.players = append(b.players[:i], b.players[i+1:]...)
			break
		}
	}
	return nil
}

func (b *scenarioBus) ListQueuedPlayers(context.Context, string) ([]core.Player, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]core.Player, len(b.players))
	copy(out, b.players)
	return out, nil
}

// AllocationDequeues returns how many matches the allocation queue has handed out.
func (b *scenarioBus) AllocationDequeues() int {
	b.allocMu.Lock()
	defer b.allocMu.Unlock()
	return b.allocDequeues
}

// Enqueued returns every player the bus received via EnqueuePlayer, in order.
func (b *scenarioBus) Enqueued() []core.Player {
	b.enqueueMu.Lock()
	defer b.enqueueMu.Unlock()
	out := make([]core.Player, len(b.enqueued))
	copy(out, b.enqueued)
	return out
}

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

// scenarioSyncStub answers every submission with a proposal seating the
// player in one fixed tracked match: the worker merges the placements until
// the match reaches the configured size, then completes it.
type scenarioSyncStub struct {
	externalv1.UnimplementedExternalMatchmakingSyncedPoolServiceServer
}

func (s *scenarioSyncStub) SubmitPlayer(_ context.Context, req *externalv1.SubmitPlayerRequest) (*externalv1.SubmitPlayerResponse, error) {
	return &externalv1.SubmitPlayerResponse{
		Update: &externalv1.ProposedMatchUpdate{
			MatchId:    "scenario-match",
			Placements: []*externalv1.PlayerPlacement{{PlayerId: req.GetPlayer().GetId()}},
		},
	}, nil
}

func (s *scenarioSyncStub) SyncPool(stream grpc.ClientStreamingServer[externalv1.SyncPoolRequest, externalv1.SyncPoolResponse]) error {
	for {
		if _, err := stream.Recv(); err != nil {
			if err == io.EOF {
				return stream.SendAndClose(&externalv1.SyncPoolResponse{})
			}
			return err
		}
	}
}

// serveBufconn serves srv over an in-process bufconn listener and returns a
// client connection dialed into it.
func serveBufconn(t *testing.T, srv *grpc.Server) *grpc.ClientConn {
	t.Helper()

	lis := bufconn.Listen(1024 * 1024)
	go func() { _ = srv.Serve(lis) }()

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}))
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = conn.Close()
		srv.GracefulStop()
	})
	return conn
}

// scenarioWorkers starts both workers against the scenario bus: the
// matchmaking worker with allocation enabled (the address only gates the
// branch — the allocator worker owns the actual seam) and the allocator
// worker over the given seam.
func scenarioWorkers(t *testing.T, ctx context.Context, bus *scenarioBus, decider worker.MatchDecider, seam ServerAllocator) {
	t.Helper()

	mm := worker.NewWorker(bus, decider, worker.WorkerConfig{
		MatchSize:   scenarioMatchSize,
		Concurrency: 1,
		// Non-empty enables allocation (design D5/D6): completed tracked
		// matches are enqueued for allocation instead of published.
		AllocatorAddr: "allocator.scenario:80",
		QueueID:       scenarioQueueID,
	})
	done := make(chan error, 1)
	go func() { done <- mm.Run(ctx) }()

	aw := NewAllocatorWorker(bus, seam, AllocatorWorkerConfig{Concurrency: 1, QueueID: scenarioQueueID})
	doneA := make(chan error, 1)
	go func() { doneA <- aw.Run(ctx) }()

	t.Cleanup(func() {
		// Both workers return promptly on cancellation; drain so a lingering
		// loop cannot leak into the next test.
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("matchmaking worker did not shut down")
		}
		select {
		case <-doneA:
		case <-time.After(2 * time.Second):
			t.Error("allocator worker did not shut down")
		}
	})
}

// stalePlayer builds a player with a stale wait budget: the time-to-match
// accounting has something to measure and dissolution re-enqueues are
// distinguishable from the original enqueue by CreatedAt.
func stalePlayer(id string) core.Player {
	return core.Player{ID: id, State: core.PlayerWaiting, CreatedAt: time.Now().Add(-time.Minute)}
}

// ---------------------------------------------------------------------------
// Scenarios
// ---------------------------------------------------------------------------

// TestScenario_MatchQueuedAllocatedPublished runs the happy-path flow end to
// end: two players are resolved by the external decider over bufconn, their
// match completes and is enqueued onto the allocation queue instead of
// published, the allocator worker allocates a server through the external
// allocator over bufconn, and the match publishes to every seated player —
// carrying the server — exactly once the allocation resolved.
func TestScenario_MatchQueuedAllocatedPublished(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The external allocator: two endpoints, round-robin.
	allocSrv := grpc.NewServer()
	allocatorv1.RegisterServerAllocatorServiceServer(allocSrv,
		external.NewReferenceAllocator(
			allocatorv1.Server{Name: "server-a", Address: "10.0.0.1:7777"},
			allocatorv1.Server{Name: "server-b", Address: "10.0.0.2:7777"},
		))

	// Decider seam over bufconn (the allocation seam is dialed below).
	deciderSrv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(deciderSrv, &scenarioSyncStub{})
	decider, err := worker.NewDeciderFromConn(ctx, serveBufconn(t, deciderSrv))
	require.NoError(t, err)

	bus := newScenarioBus()
	scenarioWorkers(t, ctx, bus, decider, NewAllocatorFromConn(serveBufconn(t, allocSrv)))

	// The players subscribe before enqueueing: their match result (and any
	// dissolution) arrives on their open subscription.
	sub1, err := bus.SubscribeMatch(ctx, "p1")
	require.NoError(t, err)
	sub2, err := bus.SubscribeMatch(ctx, "p2")
	require.NoError(t, err)

	bus.EnqueuePlayer(ctx, scenarioQueueID, stalePlayer("p1"))
	bus.EnqueuePlayer(ctx, scenarioQueueID, stalePlayer("p2"))

	// The completed match flows through the allocation queue and publishes
	// with its allocated server.
	select {
	case match := <-bus.published:
		assert.Equal(t, "scenario-match", match.MatchId)
		assert.Len(t, match.Parties, 1)
		assert.Len(t, match.Parties[0], 2)
		assert.Equal(t, "server-a", match.Server.Name)
		assert.Equal(t, "10.0.0.1:7777", match.Server.Address)
	case <-time.After(5 * time.Second):
		t.Fatal("the allocated match never published")
	}

	// The match went through the allocation queue: the queue handed it out
	// and the worker published nothing directly (allocation is enabled).
	require.Eventually(t, func() bool { return bus.AllocationDequeues() == 1 },
		2*time.Second, 10*time.Millisecond,
		"the completed match must be dequeued from the allocation queue")

	// Every seated player receives the result on their subscription.
	select {
	case event := <-sub1:
		assert.False(t, event.Dissolved)
		assert.Equal(t, "scenario-match", event.Match.MatchId)
	case <-time.After(2 * time.Second):
		t.Fatal("p1's subscription never received the match result")
	}
	select {
	case event := <-sub2:
		assert.False(t, event.Dissolved)
		assert.Equal(t, "scenario-match", event.Match.MatchId)
	case <-time.After(2 * time.Second):
		t.Fatal("p2's subscription never received the match result")
	}
}

// TestScenario_AllocatorFailureDissolves runs the failure flow end to end:
// the external allocator has no endpoints (every call fails with Internal),
// the retry cap exhausts, and the match dissolves — nothing publishes, every
// seated player is re-enqueued with a fresh wait budget, and each player's
// open subscription receives the dissolution signal. The dissolved players
// then return to matchmaking and are matched again (design D7): with the
// allocator still failing, the rematched players complete a match again,
// re-enter the allocation queue, and dissolve a second time — the churn
// cycle the design's risk register anticipates.
func TestScenario_AllocatorFailureDissolves(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// The external allocator: an empty pool rejects every allocation.
	allocSrv := grpc.NewServer()
	allocatorv1.RegisterServerAllocatorServiceServer(allocSrv, external.NewReferenceAllocator())

	deciderSrv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(deciderSrv, &scenarioSyncStub{})
	decider, err := worker.NewDeciderFromConn(ctx, serveBufconn(t, deciderSrv))
	require.NoError(t, err)

	bus := newScenarioBus()
	scenarioWorkers(t, ctx, bus, decider, NewAllocatorFromConn(serveBufconn(t, allocSrv)))

	sub1, err := bus.SubscribeMatch(ctx, "p1")
	require.NoError(t, err)
	sub2, err := bus.SubscribeMatch(ctx, "p2")
	require.NoError(t, err)

	bus.EnqueuePlayer(ctx, scenarioQueueID, stalePlayer("p1"))
	bus.EnqueuePlayer(ctx, scenarioQueueID, stalePlayer("p2"))

	// The match dissolves: the dissolution reaches both subscriptions.
	for _, sub := range []<-chan core.MatchEvent{sub1, sub2} {
		select {
		case event := <-sub:
			assert.True(t, event.Dissolved, "the subscription must receive a dissolution signal")
			assert.Equal(t, "scenario-match", event.Match.MatchId)
		case <-time.After(5 * time.Second):
			t.Fatal("the dissolution never reached the subscription")
		}
	}

	// Every seated player is re-enqueued with a fresh wait budget: the two
	// original enqueues (stale CreatedAt) are followed by the dissolution's
	// two re-enqueues. The enqueue log is append-only, so the first four
	// entries are stable even as later churn cycles append to it.
	require.Eventually(t, func() bool { return len(bus.Enqueued()) >= 4 },
		5*time.Second, 10*time.Millisecond)
	enqueued := bus.Enqueued()[:4]
	for _, p := range enqueued[2:] {
		assert.Equal(t, core.PlayerWaiting, p.State)
		assert.Greater(t, p.CreatedAt.UnixMilli(), enqueued[0].CreatedAt.UnixMilli(),
			"re-enqueued players must carry a fresh wait budget")
	}
	assert.ElementsMatch(t, []string{"p1", "p2"}, []string{enqueued[2].ID, enqueued[3].ID})

	// Nothing published: the dissolved match is not lost into a server-less
	// result.
	select {
	case match := <-bus.published:
		t.Fatalf("a dissolved match must not publish: %+v", match)
	default:
	}

	// Dissolved players return to matchmaking and are matched again: the
	// re-enqueued players complete a match again, re-enter the allocation
	// queue, and — with the allocator still failing — dissolve a second
	// time. The second dissolution on each subscription proves the full
	// churn cycle runs end to end.
	for _, sub := range []<-chan core.MatchEvent{sub1, sub2} {
		select {
		case event := <-sub:
			assert.True(t, event.Dissolved, "the rematched players must dissolve again while the allocator is down")
			assert.Equal(t, "scenario-match", event.Match.MatchId)
		case <-time.After(8 * time.Second):
			t.Fatal("the re-enqueued players never returned to matchmaking")
		}
	}
}
