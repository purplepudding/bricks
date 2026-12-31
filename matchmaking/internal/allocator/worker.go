package allocator

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// defaultAllocationRetries is the cap on retries after a failed allocation
// call when the worker's config leaves RetryCap unset — the historical
// constant cap. The initial call is not a retry: a match gets the initial
// call plus up to defaultAllocationRetries retries before it dissolves.
const defaultAllocationRetries = 3

// allocationRetryBackoff is how long the worker waits before retrying a
// failed allocation call. Retries are short-lived and bounded, so a fixed
// small backoff keeps a failing allocator from being hammered without
// slowing the retry-then-success path.
const allocationRetryBackoff = 100 * time.Millisecond

// drainDeadline bounds the retirement drain: in-flight allocations complete
// (publishing or dissolving their match) before the worker exits, and the
// allocation queue gets a bounded window to be drained (design D5).
const drainDeadline = 5 * time.Second

// drainFetchWindow bounds each dequeue attempt during the drain: the
// allocation queue's dequeue long-polls, so the drain's final empty attempt
// would otherwise wait out the dequeue window before declaring the queue
// drained. The shorter window keeps an empty-queue drain tail short while
// still picking up a match the draining match worker enqueued moments ago.
const drainFetchWindow = 500 * time.Millisecond

// AllocatorWorkerConfig holds the configuration for the allocator worker.
type AllocatorWorkerConfig struct {
	// Concurrency bounds the allocation calls the worker keeps in flight;
	// zero or negative selects the default (1). Allocation runs in this
	// worker's own loop, so it never stalls match-decision processing.
	Concurrency int32
	// QueueID is the matchmaking queue this worker serves: it dequeues from
	// that queue's allocation queue and re-enqueues dissolved players onto
	// that queue's player queue (design D7). The supervisor constructs one
	// allocator worker per registry queue.
	QueueID string
	// RetryCap bounds the allocation retries after the initial call, per
	// the queue's allocation retry configuration (design D11): a failed
	// allocation is retried up to RetryCap times before the match dissolves.
	// Zero or negative selects the default (defaultAllocationRetries), so
	// an unset config keeps the historical cap.
	RetryCap int32
}

// AllocatorWorker implements the allocation loop: dequeue a completed match
// from the allocation queue → call the external allocator → attach the
// allocated server → publish the match to every seated player. At most one
// allocation is kept in flight per match, and allocation calls are bounded
// by AllocatorWorkerConfig.Concurrency. A match whose allocation fails up
// to its retry cap dissolves: it is not published and receives no server;
// every seated player is re-enqueued with a fresh wait budget and signaled
// on their open request stream (design D7).
type AllocatorWorker struct {
	bus       core.MatchmakingBus
	allocator ServerAllocator
	cfg       AllocatorWorkerConfig

	// tracer and metrics instrument the allocation flow. With no OTel
	// provider installed — export disabled — they are no-ops and the
	// instrumentation paths cost nothing.
	tracer  trace.Tracer
	metrics allocatorMetrics

	// mu guards the in-flight registry below.
	mu       sync.Mutex
	inFlight map[string]struct{} // match ids with an allocation in progress
}

// NewAllocatorWorker creates a new AllocatorWorker instance. The allocator
// seam resolves server allocations for dequeued matches (external service);
// publishing and re-enqueueing go through the bus the worker shares with the
// matchmaking worker.
func NewAllocatorWorker(bus core.MatchmakingBus, allocator ServerAllocator, cfg AllocatorWorkerConfig) *AllocatorWorker {
	return &AllocatorWorker{
		bus:       bus,
		allocator: allocator,
		cfg:       cfg,
		tracer:    otel.Tracer(allocatorScope),
		metrics:   newAllocatorMetrics(),
		inFlight:  make(map[string]struct{}),
	}
}

// Run starts the allocator worker loop. It continuously dequeues completed
// matches from the allocation queue and allocates servers for them
// concurrently (bounded by Concurrency), publishing each match once its
// server is allocated. A duplicate redelivery of a match already being
// allocated is skipped — the in-flight allocation publishes the result — so
// at most one allocation call per match is in flight.
//
// Cancelling the context stops the dequeue loop and the worker drains:
// allocations already in flight run to completion — a match in progress
// publishes (or dissolves) rather than being abandoned — and matches still
// on the allocation queue get a bounded window to be picked up and completed.
// The drain is bounded by drainDeadline (design D5 — queue retirement stops
// the loop once seated work has drained). It returns the context's error.
func (w *AllocatorWorker) Run(ctx context.Context) error {
	// applyCtx outlives ctx: on cancellation the dequeue loop stops, but
	// allocations already in flight run to completion so a match in progress
	// publishes (or dissolves) rather than being abandoned mid-flight
	// (design D5). applyCancel releases it once the drain is done.
	applyCtx, applyCancel := context.WithCancel(context.WithoutCancel(ctx))
	defer applyCancel()

	// Bound the number of in-flight allocation calls.
	limits := make(chan struct{}, max(1, int(w.cfg.Concurrency)))

	// allocations counts the allocation goroutines: the drain waits for them
	// (bounded) before the worker exits.
	var allocations sync.WaitGroup

runLoop:
	for {
		select {
		case <-ctx.Done():
			break runLoop
		default:
		}

		match, err := w.bus.DequeueMatchAwaitingAllocation(ctx, w.cfg.QueueID)
		if err != nil {
			// Check if it's a context cancellation; otherwise the queue is
			// empty (the dequeue long-poll waited out its window) or the
			// failure is temporary — wait out the backoff and dequeue again.
			select {
			case <-ctx.Done():
				break runLoop
			default:
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}

		// At most one in-flight allocation per match.
		if !w.claim(match.MatchId, ctx) {
			continue
		}

		// Bound concurrency; if shutting down, release the claim and stop.
		select {
		case limits <- struct{}{}:
		case <-ctx.Done():
			w.finishAllocation(ctx, match.MatchId)
			break runLoop
		}

		w.startAllocation(&allocations, limits, applyCtx, match)
	}

	// Drain: seated work completes before the worker exits (design D5).
	w.drain(&allocations, limits, applyCtx)

	return ctx.Err()
}

// claim marks the match's allocation in flight, reporting false when a
// duplicate is already in flight: queue delivery is at least once, and a
// redelivered duplicate of a match whose allocation is already running is
// skipped — the in-flight allocation publishes the result, and the
// allocator's idempotency obligation caps any duplicate server claim
// regardless.
func (w *AllocatorWorker) claim(matchID string, ctx context.Context) bool {
	w.mu.Lock()
	if _, dup := w.inFlight[matchID]; dup {
		w.mu.Unlock()
		return false
	}
	w.inFlight[matchID] = struct{}{}
	w.metrics.inFlight.Add(ctx, 1)
	w.mu.Unlock()
	return true
}

// startAllocation spawns one bounded allocation: the claim is held until the
// allocation resolves (published, dissolved, or abandoned), the limits
// semaphore is released on exit, and the allocations counter marks the
// goroutine's completion for the drain. The allocation runs on the drain-safe
// context: an in-flight allocation completes after cancellation so a match in
// progress publishes rather than abandons (design D5).
func (w *AllocatorWorker) startAllocation(allocations *sync.WaitGroup, limits chan struct{}, applyCtx context.Context, match core.Match) {
	allocations.Add(1)
	go func(match core.Match) {
		defer func() {
			<-limits
			w.finishAllocation(applyCtx, match.MatchId)
			allocations.Done()
		}()
		w.allocate(applyCtx, match)
	}(match)
}

// drain completes the retirement drain: matches still on the allocation queue
// get a bounded window to be picked up and completed — the draining match
// worker may have enqueued a completed match moments ago — then every
// allocation goroutine is awaited within drainDeadline. Each dequeue attempt
// is bounded by drainFetchWindow so the queue's long-poll does not stretch
// the drain; an allocation that outlives the window publishes or dissolves in
// the background once its call resolves: retirement is bounded, not
// guaranteed-synchronous (design D5).
func (w *AllocatorWorker) drain(allocations *sync.WaitGroup, limits chan struct{}, applyCtx context.Context) {
	drainCtx, drainCancel := context.WithTimeout(context.Background(), drainDeadline)
	defer drainCancel()

fetchLoop:
	for {
		fetchCtx, fetchCancel := context.WithTimeout(drainCtx, drainFetchWindow)
		match, err := w.bus.DequeueMatchAwaitingAllocation(fetchCtx, w.cfg.QueueID)
		fetchCancel()
		if err != nil {
			// Empty window (queue drained) or a failed attempt: stop picking
			// up; the in-flight allocations still complete below.
			break fetchLoop
		}

		if !w.claim(match.MatchId, drainCtx) {
			continue
		}

		select {
		case limits <- struct{}{}:
		case <-drainCtx.Done():
			// The drain window expired before the allocation could start:
			// release the claim. The match stays acked but unallocated —
			// redelivery picks it up if the queue is ever re-added.
			w.finishAllocation(drainCtx, match.MatchId)
			break fetchLoop
		}

		w.startAllocation(allocations, limits, applyCtx, match)
	}

	// Await the in-flight allocations, bounded by the drain window.
	done := make(chan struct{})
	go func() {
		allocations.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-drainCtx.Done():
	}
}

// allocate resolves the allocation for one dequeued match: the allocator is
// called, and a successful call attaches the returned server and publishes
// the match to every seated player. A failed call is retried up to the
// queue's retry cap; on exhaustion the match dissolves (design D7).
func (w *AllocatorWorker) allocate(ctx context.Context, match core.Match) {
	retryCap := w.retryCap()
	for attempt := 0; ; attempt++ {
		server, err := w.allocator.AllocateServer(ctx, match)
		if err == nil {
			// The match carries its allocated server: publish the result to
			// every seated player. The players' request streams deliver it
			// and close — the server wait is over.
			match.Server = server
			if err := w.bus.PublishMatch(ctx, match); err != nil {
				slog.Error("failed to publish allocated match", "match", match.MatchId, "err", err)
			}
			return
		}

		slog.Warn("server allocation failed",
			"match", match.MatchId, "attempt", attempt+1, "err", err)

		if attempt >= int(retryCap) {
			// Retry cap exhausted: the match dissolves — it is not published
			// and receives no server. Every seated player returns to
			// matchmaking with a fresh wait budget and is informed of the
			// dissolution on their open request stream (design D7).
			w.dissolve(ctx, match)
			return
		}

		// Wait out the retry backoff before calling again. Shutting down
		// mid-retry stops the worker: the match is neither published nor
		// dissolved, and the players' streams keep waiting (the migration
		// plan's "abandoned safely" rollback path).
		select {
		case <-time.After(allocationRetryBackoff):
		case <-ctx.Done():
			return
		}
	}
}

// dissolve releases a match that could not be allocated: every seated player
// is re-enqueued with a fresh wait budget — the original wait was already
// consumed, and leaver cleanup is CreatedAt-based, so re-enqueueing with the
// old timestamp would evict the players immediately (design D7) — and each
// player's open request stream receives a dissolution signal alongside the
// re-enqueue. The players will be matched again automatically.
func (w *AllocatorWorker) dissolve(ctx context.Context, match core.Match) {
	ctx, span := w.tracer.Start(ctx, "matchmaking.allocate.dissolve",
		trace.WithAttributes(attribute.String("matchmaking.match.id", match.MatchId)))
	defer span.End()

	requeuedAt := time.Now()
	for _, p := range match.Players() {
		// The record is preserved as-is except the wait budget: only
		// CreatedAt and State are refreshed. QueueID and ExternalData
		// ride back to the queue with the player untouched (design D9),
		// so the player re-enters matchmaking carrying its queue and
		// blob.
		player := p
		player.CreatedAt = requeuedAt
		player.State = core.PlayerWaiting
		// Dissolution re-enqueues onto this worker's queue: the match was
		// allocated (or not) for this queue, so its players return to it.
		if err := w.bus.EnqueuePlayer(ctx, w.cfg.QueueID, player); err != nil {
			slog.Error("failed to re-enqueue player after dissolution",
				"player", p.ID, "err", err)
		}
	}

	// Signal the dissolution on every player's open request stream: they are
	// informed rather than stranded on a stream that never delivers a match
	// result.
	if err := w.bus.PublishMatchDissolved(ctx, match); err != nil {
		slog.Error("failed to signal match dissolution", "match", match.MatchId, "err", err)
	}

	w.metrics.dissolved.Add(ctx, 1)
}

// retryCap returns the retry budget for allocation calls: the queue's
// configured cap when set, the default cap otherwise (an unset config keeps
// the historical cap).
func (w *AllocatorWorker) retryCap() int32 {
	if w.cfg.RetryCap > 0 {
		return w.cfg.RetryCap
	}
	return defaultAllocationRetries
}

// finishAllocation releases a match's in-flight claim and decrements the
// in-flight backlog once its allocation has resolved (published, dissolved,
// or abandoned on shutdown).
func (w *AllocatorWorker) finishAllocation(ctx context.Context, matchID string) {
	w.mu.Lock()
	delete(w.inFlight, matchID)
	w.mu.Unlock()
	w.metrics.inFlight.Add(ctx, -1)
}
