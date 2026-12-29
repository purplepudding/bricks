# Tasks

## 1. External API contract

- [x] 1.1 Create `api/proto/bricks/external/v1/matchmaking.proto` defining the shared messages (PlayerInfo, MatchInfo, MatchPool with monotonic version, ProposedMatchUpdate with delta PlayerPlacement, team_index pinned to 0, no server fields) and the four candidate services (A1 unary SubmitPlayer + client-streaming SyncPool, A2 unary with pool piggybacked, B batch, C bidi session); doc comments carry the contract semantics: read-only player input, the immediacy obligation, and that stale pool views are validated by Bricks. Verify: `go tool buf lint` passes.
- [x] 1.2 Generate Go code into `api/pkg/pb/bricks/external/v1/` and add a `gen.go` there with a mockgen line for the external server interface, mirroring `api/pkg/pb/bricks/v1/gen.go`. Verify: `go generate ./api/proto/...` succeeds, `go build ./api/...` passes, and `mage gen` regenerates the mocks without error.

## 2. Worker seam

- [x] 2.1 Define the `MatchDecider` seam interface (per-player `Decide(ctx, player, pool)` returning `*externalv1.ProposedMatchUpdate`) and refactor `worker.NewWorker` to accept it, with the local stub strategy preserving current behavior. Verify: existing worker tests pass (`go test ./matchmaking/internal/worker/...`).
- [x] 2.2 Rework the worker loop into a concurrent dispatcher bounded by `WorkerConfig.Concurrency`, keeping multiple decisions in flight and refreshing the pool snapshot on each accept. Verify: a new test drives multiple in-flight decisions through the fake bus and shuts down cleanly on context cancellation.
- [x] 2.3 Implement the guardrail: membership (player still waiting), capacity (party count ≤ match_size), and in-flight collision checks; on reject, re-enqueue preserving `CreatedAt` with a retry cap (default 3), then drop as timed-out; count rejection reasons. Verify: unit tests cover accept, each rejection reason, and the retry-cap drop.
- [x] 2.4 Add the external service address to the matchmaking config (empty means the seam is disabled and only the local strategy runs) and wire it in `matchmaking/cmd/matchmaking-worker/main.go`. Verify: `go build ./matchmaking/...` passes and a test confirms the local strategy is used when the address is empty.

## 3. Reference external implementations

- [x] 3.1 Implement the shared `poolMatchmaker` decision core (seat players into open matches up to match_size; open a new match when none has room). Verify: a unit test seats players into the expected matches at match_size.
- [x] 3.2 Implement the four reference external servers over bufconn (A1, A2, B, C), each using the shared core and returning proposals the instant they are decided — no batching, no waiting on pool sync. Verify: a per-pattern test submits a player over bufconn and receives a `ProposedMatchUpdate`.

## 4. Benchmark harness

- [x] 4.1 Build the load generator (fixed player count and arrival rate) driving the real guardrail/dispatcher code paths against each reference implementation over bufconn. Verify: a smoke run produces published matches for all four patterns.
- [x] 4.2 Collect per-pattern metrics: players matched/sec, enqueue→MatchFound latency p50/p95/p99, requests and bytes per player, rejection rate by reason, and pool staleness (A1 version lag at decision time). Verify: a benchmark run emits the full metric set for each pattern.
- [x] 4.3 Record qualitative implementer-burden scores per pattern (reference-impl lines of code, lifecycle concepts an implementer must manage, failure modes exercised). Verify: the score summary is recorded alongside the benchmark results.
- [x] 4.4 Run the benchmark suite and record results in a working-notes file in the change directory. Verify: `benchmark-results.md` exists under `openspec/changes/add-external-matchmaking-api/` with results for all four patterns.

## 5. Integration check

- [x] 5.1 Run `go fmt ./...`, `mage test`, and `go tool buf lint` plus the breaking-change check; confirm no regressions in the existing matchmaking and api tests. Verify: the full suite passes.

## Workflow follow-up

- Winner selection happens after the benchmark results are recorded; it is not part of this change.
- Winner integration (pruning the proto tree to the winning shape, production decider wiring, external-service config/deploy) is a follow-up OpenSpec change. The fleet is no longer an optional pattern — it is the benchmark's core design and every pattern runs under it (D9); Profile 6 validated the fleet core across all four interfaces, including the concurrency-bound regime. That follow-up should also carry: early-publishing partial matches after a match-age timeout (the production remedy for the stranded tail D9 now measures), guardrail map cleanup in the long-running worker (`seated`/`retries` accumulate for the run's lifetime), and dispatcher-concurrency sizing against the service's stale window.
- Archive this change once the results are reviewed and the follow-up change is proposed.