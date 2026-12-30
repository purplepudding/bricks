# Design: add-external-matchmaking-api

## Context

See proposal.md - Why. Current state that shapes the approach:

- Match resolution is a stub: `matchmaking/cmd/matchmaking-worker/main.go` passes a `findMatch` closure that returns an empty `&matchmakingv1.Match{}` for every player.
- The worker loop (`matchmaking/internal/worker/worker.go`) is strictly sequential — dequeue → findMatch → place → publish. `WorkerConfig.Concurrency` exists but is unused.
- `MatchmakingBus.ListQueuedPlayers` already exists, so the worker can snapshot the waiting pool for the external service.
- Proto conventions: `buf.gen.yaml` uses `go_package_prefix = github.com/purplepudding/bricks/api/pkg/pb` with `paths=source_relative`, so a new `api/proto/bricks/external/v1/` tree generates into `api/pkg/pb/bricks/external/v1/` with zero config changes. Mocks follow the `api/pkg/pb/bricks/v1/gen.go` mockgen pattern, picked up by `mage gen` (`go generate ./...`).
- `docs/architecture.md` promises deployments that customize behavior "by simply implementing the gRPC endpoints we expose" — this contract is the first server-facing (customization-point) API; every existing proto is client-facing (player → Bricks).

## Goals / Non-Goals

**Goals:**
- A contract an external implementer can adopt with low effort: doc comments carry the semantics, the decision core is small and shareable, and each wire pattern imposes a minimal lifecycle.
- Evidence-based winner selection: a benchmark that measures transport cost *and* implementer burden, driving the real guardrail/dispatcher code paths rather than a mock of them.
- A worker seam that can host the winner without touching the bus or player-facing flow.

**Non-Goals:**
- Deploying or operating an external service — Bricks consumes the contract but ships no production implementation; reference impls exist only for the spike.
- Server allocation — a future component; `team_index` is always 0 and `MatchInfo`/`ProposedMatchUpdate` carry no server fields.
- Player-facing behavior changes — `RequestMatch`, enrollment, queue semantics, and leaver timeout stay as specced.
- Productionizing B or C — they exist to be measured, not to ship.

## Decisions

### D1: `external/v1` is a server-facing contract — pure gRPC, doc-comment-first

The external service is called by the worker over internal gRPC, never by players, so no `google.api.http` annotations and no gateway involvement. Because third parties implement against this tree, the protos carry the contract semantics as doc comments: player data is read-only input; proposals are returned immediately once decided; the pool view may be stale because Bricks validates. Proto package `bricks.external.v1.matchmaking`, `go_package = "bricks/external/v1/matchmaking"`, mirroring the `bricks.v1.matchmaking` convention.

Alternatives: gateway-exposed HTTP — rejected; the caller is our own worker, and annotations would imply a player-facing surface this API does not have.

### D2: Message contract — delta placements, versioned pool

- `PlayerInfo`: id, address, latency_ms, region, queued_at_unix_ms — mirrors `core.Player` minus state (state is Bricks-internal).
- `MatchInfo`: match_id, players, party_count — describes an open match Bricks holds.
- `MatchPool`: monotonic `version` + open matches — version lets the external service detect missed updates and resync (A1).
- `ProposedMatchUpdate`: match_id + repeated `PlayerPlacement`; `PlayerPlacement`: player_id + team_index (always 0 for now).
- **Placement semantics: delta.** An update carries the players *this decision seats*, not the full roster; Bricks merges placements into its open match on accept. Rationale: every unary response stays meaningful (a match fills seat-by-seat), and full-roster updates would make most `SubmitPlayer` responses empty until a match completes, skewing the benchmark's latency picture. A full-roster variant can be added later as an optional field without breaking change.

### D3: Four candidate service shapes coexist in the tree for the spike

| Shape | RPC pattern | Pool sync | In-flight | External burden |
|-------|------------|-----------|-----------|-----------------|
| A1 `ExternalMatchmakingA1` | unary `SubmitPlayer` + client-streaming `SyncPool` | streamed updates | high | medium |
| A2 `ExternalMatchmakingA2` | unary `SubmitPlayer(player, pool)` | per-request snapshot | high | low |
| B `ExternalMatchmakingB` | unary `SubmitBatch(players, pool)` | per-batch snapshot | low (batches) | low |
| C `ExternalMatchmakingC` | bidi `Session` (oneof: player / pool update) | session multiplexed | high | high |

All four live in the tree now; the winner-integration change prunes the losers (acceptable: the tree is new in this change and has no external consumers yet). B's batch controls (`max_batch_size`, `max_wait`) are worker-side config, not API fields — the external service only ever sees batches. Under the benchmark's fleet core (D9), each shape is exercised as the worker↔service interface of N independent instances sharing one queue and one common pool; the shapes are candidate interfaces, not candidate matchmakers.

### D4: Immediacy rule binds both sides

The invalid-match window is `stale_pool_view + decision_to_response + propagation`. The rule shrinks the last two terms: the external service responds the instant a decision is made (no batching, no waiting on sync, no extra work), and Bricks propagates pool updates immediately on accept — A1 pushes through the `SyncPool` stream on the same tick (never a periodic sweep); A2's next request carries the fresh pool by construction. Documented in the protos and enforced by the reference impls. B's batch window is inherently wider (players wait for the batch deadline) — a measured cost, not a defect.

### D5: Guardrail — Bricks validates every proposed update

The external service is customizable and its pool view may be stale, so the worker validates each `ProposedMatchUpdate` before accepting:

1. **Membership**: every referenced player is currently waiting (not already matched or timed out).
2. **Capacity**: resulting party count ≤ `match_size` (the existing config is the primary constraint; no server-capacity or max-pool limits yet — nothing consumes them).
3. **In-flight collision**: no player appears in another in-flight or pending proposal (concurrent submissions both see a pool without each other's pending match; this check is what prevents double-use).

On reject: re-enqueue the player preserving `CreatedAt`, with a retry cap (default 3, tunable), then drop as timed-out — existing leaver semantics apply. Rejection reasons are counted for the benchmark.

Alternatives: drop-immediately on reject — rejected; no meaningful rejection metric and players would vanish silently.

### D6: Worker seam — `MatchDecider` interface, concurrent dispatcher

`findMatch` is promoted to a `MatchDecider` seam interface, initially shaped for per-player resolution (the A1/A2 shape): `Decide(ctx, player, pool) (*externalv1.ProposedMatchUpdate, error)`. The worker becomes a dispatcher issuing up to `WorkerConfig.Concurrency` in-flight decisions, refreshing the pool snapshot on each accept. B and C don't fit the per-player shape; their pattern-specific drivers live in the harness (sharing the guardrail code), and the seam is reshaped to the winner's shape in the winner-integration change if that winner is B or C.

External address config: empty means the seam is disabled and the local strategy remains — the spike cannot regress the running worker.

### D7: Benchmark fairness and shape

Standalone harness package under `matchmaking/`, external services served in-process over `bufconn` (no network noise). All four reference impls share one `poolMatchmaker` decision core (seat players into open matches up to `match_size`, open a new match when none has room) — the benchmark measures the *transport pattern*, not different matchmakers. The harness drives the real guardrail/dispatcher code paths, not a reimplementation.

Metrics: players matched/sec; enqueue→MatchFound latency p50/p95/p99; requests and bytes per player (A2's payload amplification is the expected differentiator); rejection rate by reason; pool staleness (A1: version lag at decision time). Qualitative scores: reference-impl lines of code, lifecycle concepts an implementer must manage, failure modes exercised. Load profile: fixed player count and arrival rate, `match_size` 2 — defaults tuned during the spike.

### D8: Mocks follow the existing pattern

A new `api/pkg/pb/bricks/external/v1/gen.go` adds a mockgen line for the external server interface (mirroring `bricks/v1/gen.go`), so the fake external service in tests and the harness is contract-checked. `mage gen` picks it up automatically.

### D9: The fleet is the core design — A1/A2/B/C are its interfaces

The benchmark's core design is a **fleet**: `-fleet-instances` (default 3) independent matchmaker instances — each a real worker + one decider adapter + its own reference-service replica over `bufconn` (reusing the `WithRespondDelay` knob to widen the stale window) — each with its own decision core and possibly-stale pool view, pulling from **one shared player queue** and arbitrating seat claims through **one common match pool** (`worker.SharedMatchPool`). The pool is the arbitration point and source of truth: `TryMerge` applies capacity + seats atomically with dedupe and publishes only on grow; the per-instance views are caches that may be stale.

**Every wire pattern runs under this core.** A1, A2, B and C are the interface between the core code and the external service — the decider adapter each instance holds — not different matchmakers: all four share the same `poolMatchmaker` decision core, so the benchmark measures the interface, not the match policy. There is no standalone "fleet" pattern; N=1 is the degenerate fleet. An earlier revision treated the fleet as a fifth pattern alongside the four shapes; that framing was wrong and was removed — the fleet is the deployment the patterns run in.

Key properties:

- **Match ids are uuids** in `poolMatchmaker`, so identifiers never collide across instances and the common pool is the match-id namespace owner.
- **Completed matches stay in the pool**, so stale proposals see them full. A seat overrun surfaces as a `capacity` rejection under the guardrail's existing reason set; the `collision` reason stays reserved for in-flight player claims.
- **The loser requeues with existing retry semantics**: pool rejections run the same `prepareRejectionLocked` path as guardrail rejections (re-enqueue preserving `CreatedAt`, per-worker cap `defaultMaxRetries = 3`, then drop as timed out). Each instance has its own cap, so a losing player can be re-enqueued once per instance before dropping — at-least-once across the fleet.
- **Convergence rule** (`poolMatchmaker`): for a known match, adopt the pool roster when the pool holds more players than the local registry (seatings by other instances).
- **Worker integration is opt-in**: variadic `WithSharedPool(pool)`. In pool mode `validateProposalLocked` skips the private capacity check (delegated to `TryMerge`) and bypasses the private `openMatches` registry; private-registry mode behavior is unchanged.
- **Terminal stranding is a property, and it is measured.** A finite fleet run can end with players *stranded*: concurrent decisions on stale pool views scatter players across partial matches (the first in-flight wave opens one match per player on an empty view; compact fill then completes only some of them), and a partial match that never fills never publishes. Stranded players are not lost, requeued, or rejected — they are seated in incomplete matches. The harness therefore ends a run at **quiescence** (empty shared queue, nothing in flight: terminal players cannot be matched by waiting longer) instead of burning the full run timeout, and reports `Stranded` alongside `Matched`; the accounting identity is `Matched + Stranded + dropped + still-waiting = Players`. Early-publishing partial matches after a match-age timeout is the production remedy for the stranded tail; it is a follow-up decision, not part of this change.
- **Seat claims release on every terminal path** (found during stall diagnosis): an accepted proposal and a pool rejection both release the player's in-flight claim — the `inFlight` map holds only players awaiting a decision, which is what quiescence detection and the guardrail's collision check rely on. (The `seated`/`retries` maps still accumulate for the run's lifetime; production cleanup is a follow-up.)

This supersedes D7's `match_size` 2 default: `-match-size` (default 12) applies to all patterns, and fleet runs use player counts divisible by it so a structural remainder doesn't mask the collision signal. The harness reports per-player time-to-match (min/mean/max) alongside the aggregate p50/p95/p99.

## Risks / Trade-offs

- [A1 pool staleness inflates rejection rate] → version field enables resync; guardrail counts rejection reasons so the benchmark quantifies the tax.
- [A2 payload amplification at large pools] → bytes-per-player metric; if it dominates, the winner is A1 or a diffed-pool variant — the benchmark decides.
- [Benchmark unfairness from unequal decision quality] → shared decision core and identical policy across all four impls.
- [bufconn hides real-network effects] → accepted for the spike; the winner-integration change revalidates over the real deployment.
- [Dispatcher rework regresses the sequential worker] → seam disabled by default (empty external address); worker tests updated; leaver cleanup untouched.
- [Pruning three service shapes later is a breaking change] → acceptable and intended: no external consumers exist until after the winner ships.

## Migration Plan

1. Add `api/proto/bricks/external/v1/` protos; `buf generate`; add mockgen `gen.go`; verify build and `mage test`.
2. Add `MatchDecider` seam, dispatcher, and guardrail to the worker; wire local/stub strategy; update worker tests.
3. Implement the four reference external services over bufconn plus the harness load generator; unit-test guardrail paths (accept, membership reject, capacity reject, collision reject, retry cap).
4. Run benchmarks across all four shapes; record results (working notes file in the change directory, not an OpenSpec artifact).
5. Winner selection and integration happen in a follow-up change: prune the proto tree to the winner, production decider wiring, external-service config/deploy.

## Outcome

Winner selected 2026-12-29: **A1** (unary `SubmitPlayer` + client-streaming
`SyncPool`). Evidence: benchmark-results.md Profiles 4 and 6e — under
realistic decision latency A1 leads on throughput and tail latency (the
stale-window advantage: fleet collision rate 0.03–0.06 vs 0.66–0.70 for
request-carried-pool shapes, and retry cost compounds with delay), the sync
stream heals on break where C's session fails every in-flight submission, and
implementer burden is mid-pack. A2/B are simpler and cheaper per player but
degrade under delay; C carries the most lifecycle complexity. Winner
integration — prune to A1, rename to `ExternalMatchmakingService`, production
decider wiring, implementer docs, tracing/metrics — lands in the follow-up
change `integrate-external-matchmaking-a1`.

## Open Questions

- Final benchmark load-profile parameters (player count, arrival rate, concurrency ceiling) — defaults chosen during the spike; does not change the approach or task breakdown.
- Retry-cap value for reject re-enqueue — default 3, tuned against benchmark rejection rates.