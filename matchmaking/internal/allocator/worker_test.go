package allocator

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBus is an in-memory MatchmakingBus used to drive the allocator worker
// loop: the allocation queue feeds dequeues, publishes and dissolution
// signals are observed, and re-enqueued players are recorded.
type fakeBus struct {
	players   chan core.Player
	published chan core.Match

	// allocations carries matches the worker dequeues for allocation.
	allocations chan core.Match
	// dissolved carries matches whose dissolution was signaled.
	dissolved chan core.Match

	// requeued records players re-enqueued after a dissolution.
	mu            sync.Mutex
	requeued      []core.Player
	queuedPlayers []core.Player
}

var _ core.MatchmakingBus = (*fakeBus)(nil)

func (f *fakeBus) EnqueuePlayer(ctx context.Context, _ string, player core.Player) error {
	f.mu.Lock()
	f.requeued = append(f.requeued, player)
	f.mu.Unlock()
	select {
	case f.players <- player:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeBus) DequeuePlayer(ctx context.Context, _ string) (core.Player, error) {
	select {
	case p := <-f.players:
		return p, nil
	case <-ctx.Done():
		return core.Player{}, ctx.Err()
	}
}

func (f *fakeBus) PublishMatch(ctx context.Context, match core.Match) error {
	select {
	case f.published <- match:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeBus) PublishMatchDissolved(ctx context.Context, match core.Match) error {
	select {
	case f.dissolved <- match:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeBus) SubscribeMatch(ctx context.Context, playerID string) (<-chan core.MatchEvent, error) {
	return nil, nil
}

func (f *fakeBus) EnqueueMatchAwaitingAllocation(ctx context.Context, _ string, match core.Match) error {
	select {
	case f.allocations <- match:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeBus) DequeueMatchAwaitingAllocation(ctx context.Context, _ string) (core.Match, error) {
	select {
	case m := <-f.allocations:
		return m, nil
	case <-ctx.Done():
		return core.Match{}, ctx.Err()
	}
}

func (f *fakeBus) RemovePlayer(ctx context.Context, _, playerID string) error {
	return nil
}

func (f *fakeBus) ListQueuedPlayers(ctx context.Context, _ string) ([]core.Player, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queuedPlayers, nil
}

// RequeuedPlayers returns the players the bus received via EnqueuePlayer
// after the worker started.
func (f *fakeBus) RequeuedPlayers() []core.Player {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]core.Player, len(f.requeued))
	copy(out, f.requeued)
	return out
}

// fixedAllocator hands every match the same server — the success path's
// reference behavior.
type fixedAllocator struct{}

func (fixedAllocator) AllocateServer(_ context.Context, _ core.Match) (core.Server, error) {
	return core.Server{Name: "server-a", Address: "10.0.0.1:7777"}, nil
}

// flakyAllocator fails its first n calls and answers every one after,
// counting the calls made.
type flakyAllocator struct {
	mu        sync.Mutex
	remaining int
	calls     int
}

func (a *flakyAllocator) AllocateServer(_ context.Context, _ core.Match) (core.Server, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	if a.remaining > 0 {
		a.remaining--
		return core.Server{}, assert.AnError
	}
	return core.Server{Name: "server-a", Address: "10.0.0.1:7777"}, nil
}

func (a *flakyAllocator) CallCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// failingAllocator always fails, counting the calls made.
type failingAllocator struct {
	mu    sync.Mutex
	calls int
}

func (a *failingAllocator) AllocateServer(_ context.Context, _ core.Match) (core.Server, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	return core.Server{}, assert.AnError
}

func (a *failingAllocator) CallCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// blockingAllocator blocks every call until released and counts the calls
// made: the in-flight dedupe's test rig.
type blockingAllocator struct {
	started chan struct{}
	release chan struct{}

	mu    sync.Mutex
	calls int
}

func (a *blockingAllocator) AllocateServer(ctx context.Context, _ core.Match) (core.Server, error) {
	a.mu.Lock()
	a.calls++
	first := a.calls == 1
	a.mu.Unlock()

	// The first call signals its arrival; every call holds until released.
	if first {
		select {
		case a.started <- struct{}{}:
		case <-ctx.Done():
		}
	}
	select {
	case <-a.release:
		return core.Server{Name: "server-a", Address: "10.0.0.1:7777"}, nil
	case <-ctx.Done():
		return core.Server{}, ctx.Err()
	}
}

func (a *blockingAllocator) CallCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func seatedMatch(id string, playerIDs ...string) core.Match {
	players := make([]core.Player, 0, len(playerIDs))
	for _, id := range playerIDs {
		players = append(players, core.Player{ID: id, State: core.PlayerWaiting})
	}
	return core.Match{MatchId: id, Teams: []core.TeamSeats{{Players: players}}}
}

// TestAllocatorWorker_AllocateAndPublish verifies the allocation loop's
// happy path: a dequeued match is allocated, the returned server is
// attached, and the match publishes to every seated player.
func TestAllocatorWorker_AllocateAndPublish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:     make(chan core.Player, 4),
		published:   make(chan core.Match, 4),
		allocations: make(chan core.Match, 4),
		dissolved:   make(chan core.Match, 4),
	}

	w := NewAllocatorWorker(bus, fixedAllocator{}, AllocatorWorkerConfig{Concurrency: 1})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	bus.allocations <- seatedMatch("m1", "p1", "p2")

	select {
	case match := <-bus.published:
		assert.Equal(t, "m1", match.MatchId)
		assert.Equal(t, "server-a", match.Server.Name)
		assert.Equal(t, "10.0.0.1:7777", match.Server.Address)
		assert.Len(t, match.Players(), 2)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the allocated match to publish")
	}

	// Nothing dissolved: the match was allocated, not lost.
	select {
	case match := <-bus.dissolved:
		t.Fatalf("an allocated match must not dissolve: %v", match)
	default:
	}

	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not shut down after context cancellation")
	}
}

// TestAllocatorWorker_NoDuplicateInFlightCalls verifies the in-flight
// dedupe: a redelivered duplicate of a match whose allocation is already in
// flight is skipped — the allocator is called exactly once for the match —
// while a different match still allocates normally.
func TestAllocatorWorker_NoDuplicateInFlightCalls(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:     make(chan core.Player, 4),
		published:   make(chan core.Match, 4),
		allocations: make(chan core.Match, 4),
		dissolved:   make(chan core.Match, 4),
	}

	alloc := &blockingAllocator{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	w := NewAllocatorWorker(bus, alloc, AllocatorWorkerConfig{Concurrency: 2})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	// The first match's allocation is in flight (the call blocks).
	bus.allocations <- seatedMatch("m1", "p1", "p2")
	select {
	case <-alloc.started:
	case <-time.After(2 * time.Second):
		t.Fatal("the first allocation never started")
	}

	// A redelivered duplicate arrives while m1 is in flight: the worker
	// consumes and skips it (the in-flight allocation will publish).
	bus.allocations <- seatedMatch("m1", "p1", "p2")
	require.Eventually(t, func() bool {
		return len(bus.allocations) == 0 && alloc.CallCount() == 1
	}, 2*time.Second, 10*time.Millisecond,
		"the duplicate must be consumed and skipped, not allocated again")

	// A different match allocates normally alongside.
	bus.allocations <- seatedMatch("m2", "p3", "p4")

	// Let both allocations run, then release the blocked calls.
	time.Sleep(50 * time.Millisecond)
	close(alloc.release)

	// Both matches publish; m1's duplicate never produced a second call.
	require.Eventually(t, func() bool {
		return len(bus.published) == 2 && alloc.CallCount() == 2
	}, 2*time.Second, 10*time.Millisecond)

	ids := map[string]bool{}
	for i := 0; i < 2; i++ {
		match := <-bus.published
		ids[match.MatchId] = true
	}
	assert.True(t, ids["m1"], "m1 published")
	assert.True(t, ids["m2"], "m2 published")

	cancel()
	<-done
}

// TestAllocatorWorker_RetryThenSuccess verifies the bounded retry path:
// transient allocator failures are retried (up to the configured cap) and
// the match publishes once an attempt succeeds — the retry budget is not
// exhausted.
func TestAllocatorWorker_RetryThenSuccess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:     make(chan core.Player, 4),
		published:   make(chan core.Match, 4),
		allocations: make(chan core.Match, 4),
		dissolved:   make(chan core.Match, 4),
	}

	// Two transient failures, then success: within the configured retry cap.
	alloc := &flakyAllocator{remaining: 2}
	w := NewAllocatorWorker(bus, alloc, AllocatorWorkerConfig{Concurrency: 1, RetryCap: 2})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	bus.allocations <- seatedMatch("m1", "p1", "p2")

	select {
	case match := <-bus.published:
		assert.Equal(t, "server-a", match.Server.Name)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the retried allocation to publish")
	}

	// The initial call plus two retries: three calls, no dissolution.
	assert.Equal(t, 3, alloc.CallCount())
	select {
	case match := <-bus.dissolved:
		t.Fatalf("a retry-then-success match must not dissolve: %v", match)
	default:
	}

	cancel()
	<-done
}

// TestAllocatorWorker_RetryExhaustionDissolves verifies the dissolution path
// (design D7): when the configured retry cap is exhausted the match dissolves
// — it is not published and receives no server — every seated player is
// re-enqueued with a fresh wait budget (leaver cleanup is CreatedAt-based, so
// the stale timestamp would evict them), and a dissolution event is emitted
// per player via the bus. The cap is the worker's configured one, not a code
// constant: a cap of 2 bounds the calls to the initial call plus two retries.
func TestAllocatorWorker_RetryExhaustionDissolves(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bus := &fakeBus{
		players:     make(chan core.Player, 4),
		published:   make(chan core.Match, 4),
		allocations: make(chan core.Match, 4),
		dissolved:   make(chan core.Match, 4),
	}

	// The allocator never answers: every attempt fails.
	alloc := &failingAllocator{}
	w := NewAllocatorWorker(bus, alloc, AllocatorWorkerConfig{Concurrency: 1, RetryCap: 2})
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	staleCreatedAt := time.Now().Add(-time.Hour)
	blob := []byte(`{"tier":"gold"}`)
	bus.allocations <- core.Match{
		MatchId: "m1",
		Teams: []core.TeamSeats{{Players: []core.Player{
			{ID: "p1", State: core.PlayerWaiting, CreatedAt: staleCreatedAt, QueueID: "ranked", ExternalData: blob},
			{ID: "p2", State: core.PlayerWaiting, CreatedAt: staleCreatedAt, QueueID: "ranked", ExternalData: blob},
		}}},
	}

	// The match dissolves: the dissolution event arrives...
	select {
	case match := <-bus.dissolved:
		assert.Equal(t, "m1", match.MatchId)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the dissolution event")
	}

	// ...and nothing publishes: the dissolved match is not lost into a
	// server-less result.
	select {
	case match := <-bus.published:
		t.Fatalf("a dissolved match must not publish: %v", match)
	default:
	}

	// Every seated player is re-enqueued with a fresh wait budget: the
	// stale CreatedAt is replaced, and the players are waiting again. The
	// record rides untouched otherwise: queue id and external data survive
	// the dissolution re-enqueue (design D9).
	requeued := bus.RequeuedPlayers()
	require.Len(t, requeued, 2)
	for _, p := range requeued {
		assert.Contains(t, []string{"p1", "p2"}, p.ID)
		assert.Equal(t, core.PlayerWaiting, p.State)
		assert.Greater(t, p.CreatedAt.UnixMilli(), staleCreatedAt.UnixMilli(),
			"re-enqueued players must carry a fresh wait budget")
		assert.Equal(t, "ranked", p.QueueID,
			"dissolution re-enqueue must preserve the player's queue")
		assert.Equal(t, blob, p.ExternalData,
			"dissolution re-enqueue must preserve the player's external data")
	}

	// The configured retry cap was honored: the initial call plus the two
	// retries, then dissolution — no calls after the cap.
	require.Eventually(t, func() bool {
		return alloc.CallCount() == 3 // configured RetryCap of 2, plus the initial call
	}, 2*time.Second, 10*time.Millisecond)
	time.Sleep(150 * time.Millisecond) // give any post-cap call a chance to (not) happen
	assert.Equal(t, 3, alloc.CallCount())

	cancel()
	<-done
}
