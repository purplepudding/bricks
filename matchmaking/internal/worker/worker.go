package worker

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// Guardrail rejection reasons counted by the worker.
const (
	reasonMembership   = "membership"    // a referenced player is no longer waiting
	reasonCapacity     = "capacity"      // the merged match would exceed the match size
	reasonTeamLabel    = "team_label"    // a placement names a team not configured for the queue
	reasonTeamCapacity = "team_capacity" // a team would exceed its configured size
	reasonCollision    = "collision"     // a referenced player is claimed by another in-flight decision
	reasonNotSeated    = "not_seated"    // the proposal does not seat the player it was made for
)

// drainDeadline bounds how long the worker's retirement drain may take after
// its context is cancelled: in-flight decisions complete within the window
// and the applier applies the results it received, after which the worker
// exits regardless — a stuck decision or a slow bus call cannot wedge a
// queue's retirement (design D5).
const drainDeadline = 5 * time.Second

// WorkerConfig holds the configuration for the matchmaking worker. The knobs
// come from the queue's registry configuration (design D11): the supervisor
// builds one config per registry queue with WorkerConfigFromQueue, so a
// queue's player retry cap, leaver timeout/patchiness, and worker concurrency
// apply to its worker without a redeploy. The dead static-config mirrors
// (queue size, NATS URL) are gone — the worker never read them.
type WorkerConfig struct {
	// MatchSize is the number of players a complete match on the queue
	// needs. It is not a knob: the registry derives it from the team
	// composition (design D8).
	MatchSize int32
	// Concurrency bounds the number of decisions in flight for the queue;
	// it is the queue's worker_concurrency knob.
	Concurrency int32
	// LeaverTimeout is how long a player may wait on the queue before the
	// worker's leaver sweep removes it; LeaverPatchiness is the sweep's
	// tick interval. Both are the queue's leaver knobs (design D7).
	LeaverTimeout    time.Duration
	LeaverPatchiness time.Duration
	// QueueID is the matchmaking queue this worker serves: every queue
	// operation (player dequeue, re-enqueue, allocation enqueue, queue
	// listing, leaver sweep) is scoped to it (design D7). The supervisor
	// constructs one worker per registry queue; a single worker never
	// crosses queues.
	QueueID string
	// MaxRetries caps how often a player may be re-enqueued after its
	// proposed match update is rejected; zero selects the registry's
	// default player retry cap.
	MaxRetries int32
	// AllocatorAddr is the address of the external server allocation
	// service. Non-empty enables allocation: a completed tracked match is
	// enqueued onto the allocation queue instead of published, and the
	// allocator worker publishes the result once a server is allocated.
	// Empty disables allocation (design D6): completed matches publish
	// directly, without a server, exactly as before.
	AllocatorAddr string
	// Teams is the queue's team configuration (design D8): the guardrail
	// validates every placement against it — a placement's team label must
	// be one of the configured teams and no team may seat more players
	// than its size — and the match size derives from the team composition
	// (the sum of the team sizes). Every registry queue configures at
	// least one team; a manually constructed config without teams runs the
	// legacy match-size-only path.
	Teams []registry.Team
}

// Worker implements the matchmaking worker loop: dequeue → decide →
// validate (guardrail) → place → publish. Decisions are issued concurrently,
// bounded by WorkerConfig.Concurrency, while proposal validation and
// acceptance are serialized so the guardrail state stays consistent.
type Worker struct {
	bus     core.MatchmakingBus
	decider MatchDecider
	cfg     WorkerConfig

	// tracer and metrics instrument the decision flow (design D4/D5). With
	// no OTel provider installed — export disabled — they are no-ops and
	// the instrumentation paths cost nothing.
	tracer  trace.Tracer
	metrics workerMetrics

	// pool is the common match pool backing the worker when set (fleet
	// deployments share one pool across matchmaker instances); it is
	// immutable after construction, so no lock guards the pointer. When nil,
	// the worker's private openMatches registry is the source of truth.
	pool *SharedMatchPool

	// Guardrail and pool state; mu guards everything below.
	mu          sync.Mutex
	queue       []core.Player               // latest waiting-player snapshot (ListQueuedPlayers)
	inFlight    map[string]core.Player      // dequeued players awaiting a decision
	seated      map[string]struct{}         // players seated by accepted proposals (no longer waiting)
	retries     map[string]int              // re-enqueue count per player
	openMatches map[string][]core.TeamSeats // open-match registry: match id -> team-keyed seats
	poolVersion uint64                      // monotonic pool version, advanced on every propagation
	rejections  map[string]int64            // guardrail rejection counters by reason
}

// WorkerOption customizes a Worker beyond its config.
type WorkerOption func(*Worker)

// WithSharedPool backs the worker's open-match registry with a common pool
// shared across matchmaker instances. Pool snapshots come from the common
// pool and accepted seatings are arbitrated by it atomically: when another
// instance fills a match first, this worker's stale proposal is rejected and
// the player returns to the matchmaking queue. The worker's private
// openMatches registry is bypassed in this mode.
func WithSharedPool(pool *SharedMatchPool) WorkerOption {
	return func(w *Worker) { w.pool = pool }
}

// NewWorker creates a new Worker instance. The decider seam resolves match
// decisions for dequeued players (external service or local strategy); every
// proposed update is validated against match configuration before acceptance.
func NewWorker(bus core.MatchmakingBus, decider MatchDecider, cfg WorkerConfig, opts ...WorkerOption) *Worker {
	w := &Worker{
		bus:         bus,
		decider:     decider,
		cfg:         cfg,
		tracer:      otel.Tracer(observabilityScope),
		metrics:     newWorkerMetrics(),
		inFlight:    make(map[string]core.Player),
		seated:      make(map[string]struct{}),
		retries:     make(map[string]int),
		openMatches: make(map[string][]core.TeamSeats),
		rejections:  make(map[string]int64),
	}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

// queueAttr returns the attribute tying this worker's metric emissions to
// the queue they belong to: every worker serves exactly one queue, and the
// key matchmaking metrics are attributable to the queue each decision
// belongs to (design D11 — the queue's registry configuration drives the
// worker, and its identifier rides the emissions).
func (w *Worker) queueAttr() attribute.KeyValue {
	return attribute.String("queue", w.cfg.QueueID)
}

// Run starts the worker loop. It continuously dequeues players and issues
// match decisions concurrently (bounded by Concurrency), keeping multiple
// decisions in flight; accepted proposals are published and the pool snapshot
// is refreshed on each acceptance.
//
// Cancelling the context stops the dequeue loop and the worker drains:
// decisions already in flight run to completion — a match in progress is
// applied and published rather than abandoned — and the applier applies the
// results it received before exiting. The drain is bounded by drainDeadline
// (design D5 — queue retirement stops the worker once seated work has
// drained). It returns the context's error.
func (w *Worker) Run(ctx context.Context) error {
	// Seed the waiting-player snapshot so membership checks have a baseline.
	w.refreshQueue(ctx)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// applyCtx outlives ctx: on cancellation the dequeue loop stops, but
	// decisions already in flight and the applier keep running until seated
	// work has drained (design D5). applyCancel releases it once the drain
	// is done.
	applyCtx, applyCancel := context.WithCancel(context.WithoutCancel(ctx))
	defer applyCancel()

	// Bound the number of in-flight decisions.
	limits := make(chan struct{}, max(1, int(w.cfg.Concurrency)))
	results := make(chan decisionResult)

	// applyStop closes when the drain is done issuing work: the applier
	// exits once it has applied every result it received; a decision that
	// completes after that drops its result. applyDone closes once the
	// applier has exited.
	applyStop := make(chan struct{})
	applyDone := make(chan struct{})
	go func() {
		defer close(applyDone)
		w.applyResults(applyCtx, results, applyStop)
	}()

	// decisions counts the decision goroutines: the drain waits for them
	// (bounded) before closing the applier.
	var decisions sync.WaitGroup

	// The leaver sweep is the queue-scoped counterpart of the former
	// service-level cleanup goroutine (design D7): each worker removes
	// its own queue's leavers with the queue's timeout and patchiness.
	go w.sweepLeavers(ctx)

runLoop:
	for {
		select {
		case <-ctx.Done():
			break runLoop
		default:
		}

		player, err := w.bus.DequeuePlayer(ctx, w.cfg.QueueID)
		if err != nil {
			// Check if it's a context cancellation
			select {
			case <-ctx.Done():
				break runLoop
			default:
				// Temporary error, continue trying
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}

		// A seated player reappearing in the players queue was re-enqueued by
		// dissolution — the only path that re-enqueues seated players (design
		// D7). Its seated record is stale; clear it so the membership
		// guardrail sees the player as waiting again and it can be re-matched.
		w.clearStaleSeated(player.ID)

		// Track the player as in-flight and snapshot the pool for the decision.
		w.markInFlight(player)
		pool := w.poolSnapshot()

		// Bound concurrency; if shutting down, release the claim and stop.
		select {
		case limits <- struct{}{}:
		case <-ctx.Done():
			// Cancelling before the decision could start: release the claim;
			// the drain below runs with nothing new in flight.
			w.unmarkInFlight(player.ID)
			break runLoop
		}

		decisions.Add(1)
		go func(player core.Player, pool *externalv1.MatchPool) {
			defer func() { <-limits; decisions.Done() }()

			// One span per decision; the external delegation (when the seam
			// is active) runs as its child inside the decider. The decision
			// runs on the drain-safe context: an in-flight decision completes
			// after cancellation so a match in progress is applied and
			// published rather than abandoned (design D5).
			ctx, span := w.tracer.Start(applyCtx, "matchmaking.decide",
				trace.WithAttributes(
					attribute.String("matchmaking.player.id", player.ID),
					attribute.Int64("matchmaking.pool.version", int64(pool.GetVersion())),
				))

			// Pool version lag at decision time: the gap between the
			// worker's current version and the newest one the decider has
			// pushed to the external service. Deciders that do not report
			// a pushed version (the local strategy) record zero.
			lag := int64(0)
			if reporter, ok := w.decider.(poolVersionReporter); ok {
				if pushed := reporter.LastPushedPoolVersion(); pool.GetVersion() > pushed {
					lag = int64(pool.GetVersion() - pushed)
				}
			}
			w.metrics.versionLag.Record(ctx, lag, metric.WithAttributes(w.queueAttr()))

			start := time.Now()
			proposal, err := w.decider.Decide(ctx, player, pool)
			if err == nil {
				// Decider round-trip latency (successful decisions; failures
				// are counted by external.call_errors instead).
				w.metrics.duration.Record(ctx, float64(time.Since(start).Microseconds())/1000,
					metric.WithAttributes(w.queueAttr()))
			}

			select {
			case results <- decisionResult{player: player, proposal: proposal, err: err, span: span}:
			case <-applyStop:
				// The drain closed the applier before this result could be
				// applied: release the in-flight claim and end the span.
				w.unmarkInFlight(player.ID)
				span.End()
			}
		}(player, pool)
	}

	// Drain: seated work completes before the worker exits (design D5).
	// In-flight decisions finish within drainDeadline, then the applier is
	// closed and given the window left to apply every result it received. A
	// decision that outlives the window drops its result once the applier
	// closes, and applyCancel ends the applier's remaining bus work: a stuck
	// decision or a slow bus call cannot wedge a queue's retirement.
	drainCtx, drainCancel := context.WithTimeout(context.Background(), drainDeadline)
	defer drainCancel()

	decided := make(chan struct{})
	go func() {
		decisions.Wait()
		close(decided)
	}()

	select {
	case <-decided:
	case <-drainCtx.Done():
	}

	// Stop issuing work: the applier applies what it received, then exits.
	close(applyStop)

	select {
	case <-applyDone:
	case <-drainCtx.Done():
	}

	return ctx.Err()
}

// sweepLeavers periodically removes players that have been waiting on the
// worker's queue longer than the queue's leaver timeout (design D7) — the
// queue-scoped counterpart of the former service-level cleanup goroutine,
// driven by the queue's own knobs (design D11). It stops with the worker.
// A queue whose leaver knobs are non-positive runs no sweep: registry
// parsing defaults every unset knob, so a non-positive value only arrives
// from manually constructed configs (benchmark harnesses, tests) that
// intentionally leave leaver cleanup off.
func (w *Worker) sweepLeavers(ctx context.Context) {
	if w.cfg.LeaverTimeout <= 0 || w.cfg.LeaverPatchiness <= 0 {
		slog.Debug("leaver sweep disabled: non-positive leaver knobs",
			"queue", w.cfg.QueueID,
			"leaver_timeout", w.cfg.LeaverTimeout.String(),
			"leaver_patchiness", w.cfg.LeaverPatchiness.String())
		return
	}

	ticker := time.NewTicker(w.cfg.LeaverPatchiness)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.removeLeavers(ctx)
		}
	}
}

// removeLeavers removes the players that have been waiting on the worker's
// queue longer than the queue's leaver timeout. The queue listing is the
// source of truth for who is waiting; CreatedAt preserves wait time across
// re-enqueues, so the age is the original enqueue time.
func (w *Worker) removeLeavers(ctx context.Context) {
	players, err := w.bus.ListQueuedPlayers(ctx, w.cfg.QueueID)
	if err != nil {
		slog.Error("leaver sweep: failed to list queued players",
			"queue", w.cfg.QueueID, "err", err)
		return
	}

	now := time.Now()
	for _, player := range players {
		if now.Sub(player.CreatedAt) <= w.cfg.LeaverTimeout {
			continue
		}
		if err := w.bus.RemovePlayer(ctx, w.cfg.QueueID, player.ID); err != nil {
			slog.Error("leaver sweep: failed to remove player",
				"queue", w.cfg.QueueID, "player", player.ID, "err", err)
			continue
		}
		slog.Info("leaver sweep: removed waiting player",
			"queue", w.cfg.QueueID, "player", player.ID, "waited", now.Sub(player.CreatedAt))
	}
}

// decisionResult carries one decision outcome back to the applier.
type decisionResult struct {
	player   core.Player
	proposal *externalv1.ProposedMatchUpdate
	err      error

	// span is the decision's trace span. The applier ends it with the
	// outcome once validation has run, so the span covers the full
	// decision lifecycle (delegation + validation).
	span trace.Span
}

// applyResults validates and applies decision outcomes serially, keeping the
// guardrail state (in-flight claims, seated players, retry counts) consistent.
// It exits when the drain closes applyStop, after applying every result it
// received: seated work drains before the worker exits (design D5).
func (w *Worker) applyResults(ctx context.Context, results <-chan decisionResult, applyStop <-chan struct{}) {
	for {
		select {
		case res := <-results:
			w.handleDecision(ctx, res)
		case <-applyStop:
			return
		}
	}
}

// handleDecision applies one decision outcome: an external failure is logged
// and skipped (the player is not matched but the worker continues); a valid
// proposal is accepted (merged, pool refreshed); a rejected proposal
// re-enqueues the player preserving wait time until the retry cap, then drops
// the player as timed out. A match is published when it is a complete
// decision (empty match id — the local stub's per-player shape) or when the
// merged tracked match reaches the configured match size, so every player
// receives exactly one match result.
func (w *Worker) handleDecision(ctx context.Context, res decisionResult) {
	// finish records the decision's outcome on its span and ends it. An
	// error outcome also records the error and sets the span status; spans
	// are per-decision and never shared, so a failed call never breaks
	// tracing of subsequent decisions.
	finish := func(outcome string, err error) {
		res.span.SetAttributes(attribute.String("matchmaking.decision.outcome", outcome))
		if err != nil {
			res.span.RecordError(err)
			res.span.SetStatus(codes.Error, err.Error())
		}
		res.span.End()
	}

	w.mu.Lock()
	if res.err != nil {
		// External service failure: log with context, do not publish, continue.
		w.unmarkInFlightLocked(res.player.ID)
		w.mu.Unlock()
		finish("error", res.err)
		slog.Error("matchmaking decision failed; player not matched",
			"player", res.player.ID, "err", res.err)
		return
	}

	reason := w.validateProposalLocked(res.player, res.proposal)
	if reason != "" {
		w.unmarkInFlightLocked(res.player.ID)
		requeue := w.prepareRejectionLocked(ctx, res.player, reason)
		w.mu.Unlock()
		finish("rejected:"+reason, nil)
		if requeue != nil {
			if err := w.bus.EnqueuePlayer(ctx, w.cfg.QueueID, *requeue); err != nil {
				slog.Error("failed to re-enqueue player after proposal rejection",
					"player", res.player.ID, "err", err)
			}
		}
		return
	}

	match, publish, mergeReason := w.mergeAndSeatLocked(res.player, res.proposal)
	if mergeReason != "" {
		// The common pool rejected the seat claim: another instance filled
		// the match first (this worker's view was stale). Return the player
		// to the matchmaking queue under the same retry semantics as a
		// guardrail rejection — preserving CreatedAt until the retry cap,
		// then dropped as timed out. The player is no longer awaiting a
		// decision, so release its in-flight claim.
		w.unmarkInFlightLocked(res.player.ID)
		requeue := w.prepareRejectionLocked(ctx, res.player, mergeReason)
		w.mu.Unlock()
		finish("rejected:"+mergeReason, nil)
		if requeue != nil {
			if err := w.bus.EnqueuePlayer(ctx, w.cfg.QueueID, *requeue); err != nil {
				slog.Error("failed to re-enqueue player after pool rejection",
					"player", res.player.ID, "err", err)
			}
		}
		return
	}
	// The player is seated by an accepted proposal: it is no longer awaiting
	// a decision, so release its in-flight claim.
	w.unmarkInFlightLocked(res.player.ID)
	w.mu.Unlock()

	if id := res.proposal.GetMatchId(); id != "" {
		res.span.SetAttributes(attribute.String("matchmaking.match.id", id))
	}
	finish("accepted", nil)

	if publish {
		if w.cfg.AllocatorAddr != "" && match.MatchId != "" {
			// Allocation is enabled and the match is a tracked match that
			// just reached the configured size: enqueue it for server
			// allocation instead of publishing it (design D5). The match
			// was already evicted from the fillable pool by
			// mergeAndSeatLocked, so the pool snapshot propagated to
			// external services never offers it. The allocator worker
			// publishes the result once a server is allocated — the
			// players' wait for a published match ends there, not here,
			// so the matched/time-to-match metrics are recorded on that
			// publish path instead.
			if err := w.bus.EnqueueMatchAwaitingAllocation(ctx, w.cfg.QueueID, match); err != nil {
				slog.Error("failed to enqueue match for allocation",
					"match", match.MatchId, "err", err)
			}
		} else {
			// Players in the match receive the result.
			if err := w.bus.PublishMatch(ctx, match); err != nil {
				slog.Error("failed to publish match", "match", match.MatchId, "err", err)
			}
			// The match is published: every seated player is matched, counted
			// individually, and their enqueue-to-publish wait ends. Wait time is
			// preserved across re-enqueues, so CreatedAt is the original enqueue.
			seated := match.Players()
			for _, p := range seated {
				w.metrics.timeToMatch.Record(ctx, float64(time.Since(p.CreatedAt).Microseconds())/1000,
					metric.WithAttributes(w.queueAttr()))
			}
			w.metrics.matched.Add(ctx, int64(len(seated)), metric.WithAttributes(w.queueAttr()))
		}
	}
	// Propagate the updated pool immediately on acceptance (never a periodic
	// sweep): refresh the waiting-player snapshot and advance the pool version.
	w.refreshPool(ctx)
}

// validateProposalLocked checks a proposed update against match configuration
// and returns the rejection reason, or "" when the proposal is accepted:
//
//   - the proposal must seat the player it was made for (otherwise the player
//     would be lost: dequeued, never matched, never re-enqueued);
//   - membership: every referenced player must still be waiting (not seated
//     by an accepted proposal, not absent from the queue snapshot);
//   - capacity: the resulting party count must not exceed the match size —
//     the sum of the queue's team sizes when the queue configures teams,
//     the configured match size otherwise;
//   - team_label: with a team configuration, every placement's team label
//     must be one of the queue's configured teams (an empty or unconfigured
//     label is rejected);
//   - team_capacity: no team may seat more players than its configured size
//     (the merged open match's seats plus the delta placements);
//   - collision: no referenced player (other than the player this decision
//     is for) may be the subject of another in-flight decision — concurrent
//     decisions both see a pool without each other's pending match, and this
//     check prevents double-use.
//
// The checks run in the order the external contract documents them. With a
// shared pool the per-team capacity check is skipped: the pool arbitrates
// match-wide seat claims atomically, and per-team arbitration in the
// fleet-shared pool is tracked as a separate follow-up (design Non-Goals).
func (w *Worker) validateProposalLocked(player core.Player, proposal *externalv1.ProposedMatchUpdate) string {
	if proposal == nil || !proposalSeatsPlayer(proposal, player.ID) {
		return reasonNotSeated
	}

	for _, placement := range proposal.GetPlacements() {
		if !w.isWaitingLocked(placement.GetPlayerId(), player.ID) {
			return reasonMembership
		}
	}

	// Capacity: with a shared pool, TryMerge arbitrates seat claims
	// atomically and rejects a merged roster that exceeds the match size
	// (another instance claimed the seat first), so the check is skipped
	// here; without one, the local registry is checked. The match size is
	// the sum of the queue's team sizes when teams are configured, else the
	// configured match size.
	if w.pool == nil {
		seen := make(map[string]struct{}, len(proposal.GetPlacements()))
		for _, seats := range w.openMatches[proposal.GetMatchId()] {
			for _, player := range seats.Players {
				seen[player.ID] = struct{}{}
			}
		}
		for _, placement := range proposal.GetPlacements() {
			seen[placement.GetPlayerId()] = struct{}{}
		}
		if len(seen) > w.maxMatchSize() {
			return reasonCapacity
		}
	}

	// Team validation: the queue's teams are the only teams a placement may
	// name, and no team may exceed its size. A config without teams runs
	// the legacy match-size-only path.
	if len(w.cfg.Teams) > 0 {
		for _, placement := range proposal.GetPlacements() {
			if !w.teamConfiguredLocked(placement.GetTeamLabel()) {
				return reasonTeamLabel
			}
		}
		if w.pool == nil {
			// Count the merged seats per team: the open match's current
			// seats plus the delta placements (deduplicated by player id —
			// a placement cannot re-reference an already-seated player, the
			// membership check above rejects it, but the count is
			// defensive). A team over its size means the proposal's view
			// was stale: another claimant won the seat first.
			counts := make(map[string]int, len(w.cfg.Teams))
			for _, seats := range w.openMatches[proposal.GetMatchId()] {
				counts[seats.Label] += len(seats.Players)
			}
			seen := make(map[string]struct{}, len(proposal.GetPlacements()))
			for _, placement := range proposal.GetPlacements() {
				id := placement.GetPlayerId()
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				counts[placement.GetTeamLabel()]++
			}
			for _, team := range w.cfg.Teams {
				if counts[team.Label] > int(team.Size) {
					return reasonTeamCapacity
				}
			}
		}
	}

	for _, placement := range proposal.GetPlacements() {
		id := placement.GetPlayerId()
		if id != player.ID && w.isInFlightLocked(id) {
			return reasonCollision
		}
	}
	return ""
}

// teamConfiguredLocked reports whether the queue configures the named team.
// An empty label is never configured: a queue's teams are validated with
// non-empty labels, so a placement without one names no team.
func (w *Worker) teamConfiguredLocked(label string) bool {
	if label == "" {
		return false
	}
	for _, team := range w.cfg.Teams {
		if team.Label == label {
			return true
		}
	}
	return false
}

// isWaitingLocked reports whether the referenced player is currently waiting:
// known seated players are no longer waiting; the player being decided and
// other in-flight players are still waiting; everyone else must be present in
// the latest queue snapshot.
func (w *Worker) isWaitingLocked(id string, subject string) bool {
	if _, ok := w.seated[id]; ok {
		return false
	}
	if id == subject {
		return true
	}
	if w.isInFlightLocked(id) {
		return true
	}
	for _, p := range w.queue {
		if p.ID == id {
			return true
		}
	}
	return false
}

// mergeAndSeatLocked merges the proposal's placements into the indicated open
// match (creating it when unknown) and marks the seated players. Seated
// players carry the team they were seated on — the placement's team label is
// set on the player's record at seating (design D8) — and matches hold seats
// keyed by team label. It reports whether the match should be published: an
// empty match id seats the placements as a new untracked match — a complete
// decision, published immediately, preserving the worker's original publish
// behavior for the local stub strategy (a solo match on a multi-team queue is
// not held open pending "all teams full"); a tracked match is published only
// when every team is full, so partial matches stay in the open pool for the
// external service to fill and every player receives exactly one match
// result.
//
// With a shared pool, seat claims are arbitrated by the pool atomically:
// TryMerge seats the merged roster when it fits and reports whether the match
// just completed; when the roster does not fit (another instance claimed the
// seat first) the rejection reason is returned instead and the caller returns
// the player to the matchmaking queue. Per-team seat arbitration in the
// fleet-shared pool is tracked as a separate follow-up (design Non-Goals):
// the pool arbitrates match-wide claims and pool-mode matches hold the flat
// roster as a single seat group. The third return value is the rejection
// reason, "" when the merge was accepted.
func (w *Worker) mergeAndSeatLocked(player core.Player, proposal *externalv1.ProposedMatchUpdate) (core.Match, bool, string) {
	matchID := proposal.GetMatchId()

	// Resolve player objects: the subject from the decision, other referenced
	// players from the queue snapshot (membership guarantees they are there).
	// Placed players carry the team they are seated on; existing seated
	// players already carry the label set at their seating.
	merged := make([]core.Player, 0, w.openSeatsLocked(matchID)+len(proposal.GetPlacements()))
	index := make(map[string]int, cap(merged))
	add := func(p core.Player) {
		if _, dup := index[p.ID]; dup {
			return
		}
		index[p.ID] = len(merged)
		merged = append(merged, p)
	}
	// addOn seats the player on the named team: the record carries the team
	// label, so the match's seats can be keyed by label.
	addOn := func(p core.Player, label string) {
		p.TeamLabel = label
		add(p)
	}

	if w.pool != nil {
		// Common-pool mode: resolve the subject and any referenced players
		// still visible in this worker's queue snapshot, then let the pool
		// arbitrate seat claims atomically. Players already seated by other
		// instances are already in the pool's roster and are deduplicated by
		// TryMerge; a roster that does not fit means another instance claimed
		// the seat first and the caller requeues this player.
		for _, placement := range proposal.GetPlacements() {
			if placement.GetPlayerId() == player.ID {
				add(player)
				continue
			}
			if p, ok := w.findQueuedLocked(placement.GetPlayerId()); ok {
				add(p)
			}
		}
		roster, publish, reason := w.pool.TryMerge(matchID, merged)
		if reason != "" {
			return core.Match{}, false, reason
		}
		for _, p := range roster {
			w.seated[p.ID] = struct{}{}
		}
		return core.Match{
			MatchId: matchID,
			Teams:   []core.TeamSeats{{Players: roster}},
		}, publish, ""
	}

	if matchID == "" {
		// New untracked match: seat the proposal's players directly. The
		// proposal is a complete decision, so it is published immediately.
		for _, placement := range proposal.GetPlacements() {
			if placement.GetPlayerId() == player.ID {
				addOn(player, placement.GetTeamLabel())
				continue
			}
			if p, ok := w.findQueuedLocked(placement.GetPlayerId()); ok {
				addOn(p, placement.GetTeamLabel())
			}
		}
		for _, p := range merged {
			w.seated[p.ID] = struct{}{}
		}
		return core.Match{
			MatchId: matchID,
			Teams:   w.seatsLocked(merged),
		}, true, ""
	}

	// Merge into the open match: existing seated players first, then the
	// delta placements. The match publishes only when this acceptance fills
	// its last open seat — every team full, or the roster at the configured
	// match size without a team configuration — so partial matches stay in
	// the open pool for the external service to fill. A full match can
	// receive no further accepted placements (the capacity and team-capacity
	// checks reject them), and a merge that adds no seat never republishes a
	// completed match.
	before := w.openSeatsLocked(matchID)
	for _, seats := range w.openMatches[matchID] {
		for _, existing := range seats.Players {
			add(existing)
		}
	}
	for _, placement := range proposal.GetPlacements() {
		if placement.GetPlayerId() == player.ID {
			addOn(player, placement.GetTeamLabel())
			continue
		}
		if p, ok := w.findQueuedLocked(placement.GetPlayerId()); ok {
			addOn(p, placement.GetTeamLabel())
		}
	}
	seats := w.seatsLocked(merged)
	for _, p := range merged {
		w.seated[p.ID] = struct{}{}
	}

	publish := len(merged) > before && w.matchCompleteLocked(merged)
	if publish {
		// Evict the completed match: the pool only carries matches that can
		// still be filled, so the snapshot propagated to external services
		// stays bounded by in-flight and partial matches instead of growing
		// with every decision ever applied.
		delete(w.openMatches, matchID)
	} else {
		w.openMatches[matchID] = seats
	}
	return core.Match{
		MatchId: matchID,
		Teams:   seats,
	}, publish, ""
}

// openSeatsLocked returns the number of players seated in the open match.
func (w *Worker) openSeatsLocked(matchID string) int {
	var total int
	for _, seats := range w.openMatches[matchID] {
		total += len(seats.Players)
	}
	return total
}

// seatsLocked groups seated players into team-keyed seats (design D8). With
// a team configuration, seats are keyed by the team label each player was
// seated on, in the queue's team order; without one, the match holds a
// single unlabelled seat group — the legacy shape.
func (w *Worker) seatsLocked(players []core.Player) []core.TeamSeats {
	if len(w.cfg.Teams) == 0 {
		return []core.TeamSeats{{Players: players}}
	}
	seats := make([]core.TeamSeats, 0, len(w.cfg.Teams))
	for _, team := range w.cfg.Teams {
		var seated []core.Player
		for _, p := range players {
			if p.TeamLabel == team.Label {
				seated = append(seated, p)
			}
		}
		if len(seated) > 0 {
			seats = append(seats, core.TeamSeats{Label: team.Label, Players: seated})
		}
	}
	return seats
}

// matchCompleteLocked reports whether the merged roster completes the match:
// with a team configuration, every configured team is seated exactly to its
// size (a match is complete when every team is full, design D8); without one,
// the roster reaches the configured match size.
func (w *Worker) matchCompleteLocked(merged []core.Player) bool {
	if len(w.cfg.Teams) > 0 {
		counts := make(map[string]int, len(w.cfg.Teams))
		for _, p := range merged {
			counts[p.TeamLabel]++
		}
		for _, team := range w.cfg.Teams {
			if counts[team.Label] != int(team.Size) {
				return false
			}
		}
		return true
	}
	return len(merged) >= w.maxMatchSize()
}

// prepareRejectionLocked counts the rejection and decides the player's fate:
// re-enqueue preserving CreatedAt while under the retry cap, otherwise drop
// as timed out (existing leaver semantics apply; the player is not published).
func (w *Worker) prepareRejectionLocked(ctx context.Context, player core.Player, reason string) *core.Player {
	w.rejections[reason]++
	// Mirror the in-process counter on the OTel counter at the same
	// increment point (design D5), attributed to the reason and to the
	// queue the rejection belongs to.
	w.metrics.rejections.Add(ctx, 1, metric.WithAttributes(
		attribute.String("reason", reason),
		w.queueAttr(),
	))

	attempts := w.retries[player.ID]
	if attempts >= w.maxRetries() {
		delete(w.retries, player.ID)
		slog.Warn("dropping player as timed out: proposal retry cap exhausted",
			"player", player.ID, "reason", reason, "attempts", attempts)
		return nil
	}
	w.retries[player.ID] = attempts + 1
	// Preserve wait time: the original record, including CreatedAt, is
	// re-enqueued as-is.
	requeued := player
	return &requeued
}

// poolSnapshot builds the current open match pool for a decision. With a
// shared pool, the common pool is the source of truth and its snapshot (which
// retains completed matches so stale proposals can see they are full) is
// served directly; otherwise the worker's private registry is used. The
// version advances monotonically on every propagation (each acceptance).
func (w *Worker) poolSnapshot() *externalv1.MatchPool {
	if w.pool != nil {
		return w.pool.Snapshot()
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	pool := &externalv1.MatchPool{Version: w.poolVersion}
	ids := make([]string, 0, len(w.openMatches))
	for id := range w.openMatches {
		ids = append(ids, id)
	}
	sort.Strings(ids) // deterministic pool ordering
	for _, id := range ids {
		seats := w.openMatches[id]
		info := &externalv1.MatchInfo{
			MatchId: id,
		}
		var total int32
		occupied := make(map[string]int32, len(w.cfg.Teams))
		for _, seat := range seats {
			total += int32(len(seat.Players))
			occupied[seat.Label] += int32(len(seat.Players))
			info.Players = append(info.Players, playerInfoList(seat.Players)...)
		}
		// party_count is the match-wide figure; per-team occupancy tells
		// the external service which teams the match has and which still
		// have room: one entry per configured team, in the queue's team
		// order — a team with no seats yet is listed with seated zero, so
		// a service can see it has room and fill it. A queue without a
		// team configuration seats no teams and carries no occupancy.
		for _, team := range w.cfg.Teams {
			info.Teams = append(info.Teams, &externalv1.TeamOccupancy{
				Label:  team.Label,
				Size:   team.Size,
				Seated: occupied[team.Label],
			})
		}
		info.PartyCount = total
		pool.Matches = append(pool.Matches, info)
	}
	return pool
}

// refreshQueue re-reads the waiting-player snapshot from the bus.
func (w *Worker) refreshQueue(ctx context.Context) {
	players, err := w.bus.ListQueuedPlayers(ctx, w.cfg.QueueID)
	if err != nil {
		slog.Error("failed to list queued players", "err", err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.queue = players
}

// refreshPool propagates the updated pool immediately after an acceptance:
// the waiting-player snapshot is re-read and the pool version advances.
func (w *Worker) refreshPool(ctx context.Context) {
	players, err := w.bus.ListQueuedPlayers(ctx, w.cfg.QueueID)
	if err != nil {
		slog.Error("failed to refresh queued players after acceptance", "err", err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.poolVersion++
	if err == nil {
		w.queue = players
	}
}

// clearStaleSeated drops the seated record of a player that reappeared in
// the players queue. Seated players leave the queue by construction (they
// are dequeued when seated), so a seated ID coming back means dissolution
// re-enqueued it (design D7): the record is stale and must not make the
// membership guardrail reject the player's next decision — dissolved players
// return to matchmaking and are matched again automatically.
func (w *Worker) clearStaleSeated(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.seated[id]; ok {
		delete(w.seated, id)
		slog.Info("dissolved player returned to matchmaking: stale seated record cleared",
			"player", id)
	}
}

func (w *Worker) markInFlight(player core.Player) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.inFlight[player.ID] = player
}

func (w *Worker) unmarkInFlight(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.unmarkInFlightLocked(id)
}

func (w *Worker) unmarkInFlightLocked(id string) {
	delete(w.inFlight, id)
}

func (w *Worker) isInFlightLocked(id string) bool {
	_, ok := w.inFlight[id]
	return ok
}

func (w *Worker) findQueuedLocked(id string) (core.Player, bool) {
	for _, p := range w.queue {
		if p.ID == id {
			return p, true
		}
	}
	return core.Player{}, false
}

// maxMatchSize is the match-wide capacity ceiling: the sum of the queue's
// team sizes when the queue configures teams (design D8), the configured
// match size otherwise.
func (w *Worker) maxMatchSize() int {
	if len(w.cfg.Teams) > 0 {
		var total int
		for _, team := range w.cfg.Teams {
			total += int(team.Size)
		}
		return total
	}
	return max(int(w.cfg.MatchSize), 1)
}

func (w *Worker) maxRetries() int {
	if w.cfg.MaxRetries <= 0 {
		// The registry is the source of truth for the default (design
		// D11); this fallback serves manually constructed configs that
		// leave the knob unset (benchmark harnesses, tests).
		return int(registry.DefaultPlayerRetryCap)
	}
	return int(w.cfg.MaxRetries)
}

// proposalSeatsPlayer reports whether the proposal seats the named player.
func proposalSeatsPlayer(proposal *externalv1.ProposedMatchUpdate, playerID string) bool {
	for _, placement := range proposal.GetPlacements() {
		if placement.GetPlayerId() == playerID {
			return true
		}
	}
	return false
}

// InFlightCount returns the number of players dequeued but still awaiting a
// decision (accepted and rejected players release their claim). The benchmark
// harness uses this to detect quiescence: with an empty queue and nothing in
// flight, no further match can be produced.
func (w *Worker) InFlightCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.inFlight)
}

// Waiters returns the players still waiting on the worker's queue: the bus's
// listing minus the players the worker has seated or has a decision in flight
// for. Queue retirement uses it to signal the players still waiting when a
// queue is removed (design D5): the worker owns the seated and in-flight
// state, so it owns the waiter view. The player stream is never purged on
// dequeue, so the listing alone over-reports — players seated by accepted
// proposals and players dequeued for a decision are subtracted.
func (w *Worker) Waiters(ctx context.Context) ([]core.Player, error) {
	players, err := w.bus.ListQueuedPlayers(ctx, w.cfg.QueueID)
	if err != nil {
		return nil, err
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	waiters := make([]core.Player, 0, len(players))
	for _, p := range players {
		if _, ok := w.seated[p.ID]; ok {
			continue // seated by an accepted proposal: no longer waiting
		}
		if _, ok := w.inFlight[p.ID]; ok {
			continue // dequeued with a decision in flight: not waiting
		}
		waiters = append(waiters, p)
	}
	return waiters, nil
}

// RejectionsByReason returns a copy of the guardrail rejection counters keyed
// by rejection reason ("membership", "capacity", "collision", "not_seated").
// The benchmark harness uses these to quantify the guardrail tax per wire
// pattern.
func (w *Worker) RejectionsByReason() map[string]int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(map[string]int64, len(w.rejections))
	for reason, count := range w.rejections {
		out[reason] = count
	}
	return out
}
