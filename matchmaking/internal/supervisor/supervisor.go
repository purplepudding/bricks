// Package supervisor reconciles the matchmaking service's per-queue workers
// and allocation loops with the live queue registry: exactly one match worker
// and one allocation loop per configured queue (design D5). A queue added to
// the registry gets its worker and allocation loop started; a queue removed
// from the registry gets them stopped.
//
// The supervisor is the matchmaking-worker binary's entrypoint: it serves
// every queue the settings service configures, replacing the former single
// statically-configured worker and the retired standalone allocator-worker, so
// queue lifecycle lives in one place. Match-side state (seated players, open
// matches, pool versions) is process-local to each queue's worker, so the
// reconciliation assumes a single supervisor replica per fleet; queue-ownership
// claims across replicas are out of scope (design D5, Non-Goals).
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/purplepudding/bricks/lib/clients/grpccli"
	"github.com/purplepudding/bricks/matchmaking/internal/allocator"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/purplepudding/bricks/matchmaking/internal/worker"
	"google.golang.org/grpc"
)

// reconcileInterval is how often the supervisor reconciles beyond the
// registry's change signals: a queue whose start failed — its external service
// unreachable when the queue was added, say — gets its worker and allocation
// loop retried, so "exactly one per configured queue" holds without waiting
// for the next settings write. Reconciliation is a cheap, idempotent map diff
// over a handful of queues.
const reconcileInterval = 5 * time.Second

// retireTimeout bounds a queue's retirement work — listing the players still
// waiting and signaling their dissolution — after the queue's worker and
// allocation loop have exited: retirement never hangs on the bus or the
// worker's state (design D5). The queue's stop itself is acknowledged
// immediately; only the retirement follow-up is bounded.
const retireTimeout = 5 * time.Second

// Supervisor reconciles one match worker and one allocation loop per registry
// queue against the live registry: queues added since the last reconciliation
// get theirs started, and queues removed from it get theirs stopped.
type Supervisor struct {
	bus  core.MatchmakingBus
	live *registry.Live

	// mu guards the running-queues registry below.
	mu      sync.Mutex
	running map[string]*queueRun
}

// queueRun is one queue's lifecycle: the context its worker and allocation
// loop run under, the queue's match worker (retirement reads its waiter
// view once the loops have exited), and the channel that closes once both
// loops have exited. The queue's connections close after its loops exit.
type queueRun struct {
	cancel context.CancelFunc
	worker *worker.Worker
	done   chan struct{}
}

// New builds a supervisor that reconciles workers and allocation loops for
// the queues live holds, consuming, publishing, and allocating through bus.
func New(bus core.MatchmakingBus, live *registry.Live) *Supervisor {
	return &Supervisor{bus: bus, live: live, running: make(map[string]*queueRun)}
}

// Run reconciles the registry until ctx is cancelled: every queue the live
// registry configures gets exactly one match worker and one allocation loop
// started, and every queue removed from the registry gets theirs stopped.
//
// The first reconciliation starts everything the live registry already
// configures (the registry source's boot fetch). After that, every registry
// change signal and every reconcileInterval tick reconciles: added queues
// start, removed queues stop, and queues whose start failed are retried.
// Cancelling ctx stops every running queue and returns the context's error.
func (s *Supervisor) Run(ctx context.Context) error {
	// Subscribe to the change signal before the first reconciliation so an
	// apply landing between the two cannot be missed: the signal coalesces,
	// and reconciliation always reads the full current registry.
	changes := s.live.Changed()

	s.reconcile(ctx)

	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			s.stopAll()
			return ctx.Err()
		case <-changes:
			s.reconcile(ctx)
		case <-ticker.C:
			s.reconcile(ctx)
		}
	}
}

// reconcile converges the running queues on the live registry: every
// configured queue without a running worker and allocation loop gets one
// started, and every running queue absent from the registry gets stopped.
func (s *Supervisor) reconcile(ctx context.Context) {
	current := s.live.Current()

	s.mu.Lock()
	defer s.mu.Unlock()

	// Start the queues added since the last reconciliation. A queue whose
	// start fails is left unstarted and logged; the next reconciliation
	// retries it.
	for _, queue := range current.Queues() {
		if _, ok := s.running[queue.QueueID]; ok {
			continue
		}
		run, err := s.startQueue(ctx, queue)
		if err != nil {
			slog.Error("supervisor: failed to start queue; will retry",
				"queue", queue.QueueID, "err", err)
			continue
		}
		s.running[queue.QueueID] = run
		slog.Info("supervisor: started queue",
			"queue", queue.QueueID,
			"match_size", queue.MatchSize(),
			"teams", len(queue.Teams),
			"allocation_enabled", queue.AllocatorAddr != "")
	}

	// Stop the queues removed from the registry: the worker and allocation
	// loop stop with their queue. The stop is acknowledged immediately — the
	// queue leaves the running set and Queues() — and retirement runs
	// asynchronously: the loops drain their seated work (a match in progress
	// publishes rather than abandons, design D5), then the players still
	// waiting are signaled dissolved and removed from the queue.
	for queueID, run := range s.running {
		if current.Has(queueID) {
			continue
		}
		run.cancel()
		delete(s.running, queueID)
		slog.Info("supervisor: stopped queue", "queue", queueID)
		go s.retire(queueID, run)
	}
}

// retire completes a queue's retirement after its worker and allocation loop
// have exited: the players still waiting on the queue get their dissolution
// signaled and are removed from it (design D5). It runs asynchronously after
// the queue leaves the running set — the stop itself is acknowledged
// immediately, and the bounded waiter work must not block reconciliation.
//
// The queue's re-addition is honored: if the live registry configures the
// queue again before retirement completes, a new run serves it — its waiting
// players are matched again, not dissolved.
func (s *Supervisor) retire(queueID string, run *queueRun) {
	// Wait for the queue's loops to drain seated work before reading the
	// waiter view: the worker's seated and in-flight state settles as its
	// drain completes, and the retirement is bounded by the loops' own
	// drain deadline plus this bounded window.
	<-run.done

	// Re-check the live registry: a queue re-added while its retirement was
	// in flight is served by a new run. Dissolving its waiters would fight
	// the new worker's matches — skip the dissolution.
	if s.live.Has(queueID) {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), retireTimeout)
	defer cancel()

	waiters, err := run.worker.Waiters(ctx)
	if err != nil {
		slog.Warn("supervisor: could not list waiters for retirement",
			"queue", queueID, "err", err)
		return
	}

	for _, player := range waiters {
		// The queue has no match to dissolve: signal the dissolution for
		// the player alone, so the player-facing path reports the match
		// that never was rather than leaving the player waiting on a queue
		// that no longer exists.
		match := core.Match{
			Teams: []core.TeamSeats{{Players: []core.Player{player}}},
		}
		if err := s.bus.PublishMatchDissolved(ctx, match); err != nil {
			slog.Warn("supervisor: failed to signal player dissolution",
				"queue", queueID, "player", player.ID, "err", err)
		}
		// Remove the player from the queue: best effort — the queue's
		// stream entry is the player's waiter record, and a failed removal
		// leaves it listed until the queue is re-added and served again.
		if err := s.bus.RemovePlayer(ctx, queueID, player.ID); err != nil {
			slog.Warn("supervisor: failed to remove player from retired queue",
				"queue", queueID, "player", player.ID, "err", err)
		}
		slog.Info("supervisor: dissolved waiting player",
			"queue", queueID, "player", player.ID)
	}
}

// Queues returns the identifiers of the queues the supervisor is currently
// running a worker and allocation loop for, sorted: the supervisor's view of
// its reconciliation. A queue appears here once its run has started and
// disappears once it has been stopped — the stop's cancellation happens
// before the queue leaves the list.
func (s *Supervisor) Queues() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.running))
	for id := range s.running {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// stopAll cancels every running queue's context: the supervisor is shutting
// down and no queue should keep running.
func (s *Supervisor) stopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, run := range s.running {
		run.cancel()
	}
}

// startQueue starts one queue's match worker and allocation loop under a
// context the supervisor cancels when the queue is removed from the registry.
//
// The worker's decider is built on the queue's configuration: the external
// matchmaking seam on a connection the supervisor owns when the queue
// configures an endpoint, the local strategy otherwise — whose solo matches
// carry the queue's team labels. The allocation loop starts only for queues
// that configure an allocator: with none, completed matches publish directly
// and the queue's allocation stream carries nothing (design D6). Cancelling
// the queue's context stops both loops; the connections close after them, so
// a retired queue leaves no healing loop or connection behind.
func (s *Supervisor) startQueue(ctx context.Context, queue registry.Queue) (*queueRun, error) {
	qctx, cancel := context.WithCancel(ctx)
	run := &queueRun{cancel: cancel, done: make(chan struct{})}

	decider, deciderConn, err := buildDecider(qctx, queue)
	if err != nil {
		cancel()
		return nil, err
	}

	w := worker.NewWorker(s.bus, decider, worker.WorkerConfigFromQueue(queue))
	run.worker = w

	// The allocation loop: the queue's allocator on a connection the
	// supervisor owns, scoped to the queue by its registry configuration
	// (design D7/D11).
	var allocWorker *allocator.AllocatorWorker
	var allocConn *grpc.ClientConn
	if queue.AllocatorAddr != "" {
		allocConn, err = grpccli.New(queue.AllocatorAddr)
		if err != nil {
			_ = deciderConn.Close()
			cancel()
			return nil, fmt.Errorf("dial external allocator service %q: %w", queue.AllocatorAddr, err)
		}
		allocWorker = allocator.NewAllocatorWorker(s.bus,
			allocator.NewAllocatorFromConn(allocConn),
			allocator.AllocatorWorkerConfigFromQueue(queue))
	}

	go func() {
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := w.Run(qctx); err != nil && !errors.Is(err, context.Canceled) {
				slog.Error("match worker exited", "queue", queue.QueueID, "err", err)
			}
		}()
		if allocWorker != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := allocWorker.Run(qctx); err != nil && !errors.Is(err, context.Canceled) {
					slog.Error("allocation loop exited", "queue", queue.QueueID, "err", err)
				}
			}()
		}
		wg.Wait()

		// The queue's loops have exited: close the connections they ran on.
		if deciderConn != nil {
			_ = deciderConn.Close()
		}
		if allocConn != nil {
			_ = allocConn.Close()
		}
		close(run.done)
	}()

	return run, nil
}

// buildDecider builds the queue's match decider. A queue that configures an
// external matchmaking endpoint gets the external seam on a connection the
// supervisor owns — the pool sync stream opens on qctx and the decider's
// healing loop stops with it — or, when the queue configures none, the local
// strategy, whose solo matches carry the queue's team labels (design D6). A
// dial or stream-open failure is returned: the supervisor retries the queue
// on the next reconciliation rather than running it half-wired.
func buildDecider(qctx context.Context, queue registry.Queue) (worker.MatchDecider, *grpc.ClientConn, error) {
	if queue.ExternalMatchmakingAddr == "" {
		return worker.NewLocalStubDecider(queue.Teams), nil, nil
	}

	cc, err := grpccli.New(queue.ExternalMatchmakingAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("dial external matchmaking service %q: %w", queue.ExternalMatchmakingAddr, err)
	}

	decider, err := worker.NewDeciderFromConn(qctx, cc, queue.QueueID)
	if err != nil {
		_ = cc.Close()
		return nil, nil, fmt.Errorf("open pool sync stream for queue %q: %w", queue.QueueID, err)
	}
	return decider, cc, nil
}
