package benchmark

import (
	"context"
	"sync"

	"github.com/purplepudding/bricks/matchmaking/internal/core"
)

// benchmarkQueueID is the queue the harness drives: the harness bus is
// single-queue and ignores the id carried on its calls; every instance of the
// fleet pulls from this one queue.
const benchmarkQueueID = "benchmark"

// harnessBus is an in-memory MatchmakingBus for benchmark runs: players are
// enqueued by the load generator, dequeued FIFO by the worker, and published
// matches are delivered to a callback for latency accounting. ListQueuedPlayers
// returns the current waiting snapshot — the same view the worker's guardrail
// membership check consults — so the real guardrail code paths run unchanged.
type harnessBus struct {
	mu      sync.Mutex
	cond    *sync.Cond
	queue   []core.Player
	publish func(core.Match)
}

var _ core.MatchmakingBus = (*harnessBus)(nil)

func newHarnessBus(publish func(core.Match)) *harnessBus {
	b := &harnessBus{publish: publish}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *harnessBus) EnqueuePlayer(_ context.Context, _ string, player core.Player) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.queue = append(b.queue, player)
	b.cond.Signal()
	return nil
}

// DequeuePlayer pops the oldest waiting player, blocking until one arrives or
// the context is cancelled.
func (b *harnessBus) DequeuePlayer(ctx context.Context, _ string) (core.Player, error) {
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
	for len(b.queue) == 0 {
		if ctx.Err() != nil {
			return core.Player{}, ctx.Err()
		}
		b.cond.Wait()
	}
	p := b.queue[0]
	b.queue = b.queue[1:]
	return p, nil
}

func (b *harnessBus) PublishMatch(_ context.Context, match core.Match) error {
	if b.publish != nil {
		b.publish(match)
	}
	return nil
}

func (b *harnessBus) PublishMatchDissolved(_ context.Context, _ core.Match) error {
	return nil
}

func (b *harnessBus) SubscribeMatch(context.Context, string) (<-chan core.MatchEvent, error) {
	return nil, nil
}

func (b *harnessBus) EnqueueMatchAwaitingAllocation(_ context.Context, _ string, _ core.Match) error {
	return nil
}

// DequeueMatchAwaitingAllocation is not implemented: the benchmark harness
// runs the worker with allocation disabled, so the allocation queue is never
// exercised.
func (b *harnessBus) DequeueMatchAwaitingAllocation(ctx context.Context, _ string) (core.Match, error) {
	return core.Match{}, ctx.Err()
}

func (b *harnessBus) RemovePlayer(_ context.Context, _, playerID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, p := range b.queue {
		if p.ID == playerID {
			b.queue = append(b.queue[:i], b.queue[i+1:]...)
			break
		}
	}
	return nil
}

func (b *harnessBus) ListQueuedPlayers(context.Context, string) ([]core.Player, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]core.Player, len(b.queue))
	copy(out, b.queue)
	return out, nil
}
