# Proposal: add-external-matchmaking-api

## Why

Matchmaking resolution is today a TODO stub inside the worker (`matchmaking-worker` returns an empty match for every player), and Bricks' architecture promises that a deployment can customize behavior "by simply implementing the gRPC endpoints we expose" rather than forking Bricks code. This change introduces Bricks' first externally implemented API: a contract under which a third-party service receives the matchmaking information Bricks has collected and returns proposed match updates as it sees fit. Because the right wire pattern for that contract is not yet proven, the change also spikes and benchmarks candidate interaction patterns so the winner is chosen on evidence before production integration.

## What Changes

- New API doc tree `api/proto/bricks/external/v1/` defining the external matchmaking contract: shared messages (`PlayerInfo`, `MatchInfo`, `MatchPool`, `ProposedMatchUpdate`, `PlayerPlacement`) plus four candidate service shapes — A1 (unary player submit + unidirectional pool-sync stream), A2 (unary submit with the pool piggybacked on each request), B (batch submit), C (bidirectional session). Generates into `api/pkg/pb/bricks/external/v1/` with no buf config changes (existing `go_package_prefix` + `paths=source_relative`).
- No `google.api.http` annotations: this is an internal gRPC contract called by the worker, not gateway-fronted. Proto doc comments carry the contract semantics for external implementers (player data is read-only input; proposals are returned immediately once decided; the pool view may be stale because Bricks validates).
- New `gen.go` under `api/pkg/pb/bricks/external/v1/` with a mockgen line for the external server interface, mirroring the existing `bricks/v1` mock pattern so the fake external service in tests/benchmarks is contract-checked.
- Worker seam: the `findMatch` closure in `worker.NewWorker` is promoted to a `MatchDecider` seam interface, and the worker loop becomes a concurrent dispatcher (bounded by the already-present `WorkerConfig.Concurrency`) so multiple proposals can be in flight at once.
- Guardrail in the worker: every `ProposedMatchUpdate` is validated against match configuration (party count within `match_size`, players still waiting, no in-flight collision) before acceptance. Rejection re-enqueues the player preserving wait time, with a retry cap, then drops as timed-out.
- Immediacy rule, documented in the protos and enforced by the reference impls: the external service returns a proposed update the instant it is decided; Bricks propagates pool updates immediately on acceptance (A1: push through the stream on acceptance, never a periodic sweep; A2: the next request carries the fresh pool).
- Spike: four reference external-service implementations sharing one pool-matchmaker decision core, exercised over bufconn in an in-process benchmark harness. Metrics: players matched/sec, enqueue→MatchFound latency (p50/p95/p99), requests and bytes per player, rejection rate, pool staleness — plus qualitative implementer-burden scores (contract clarity, lifecycle complexity).
- Out of scope: choosing the winner, pruning the losing service shapes, production decider wiring, and external-service deployment/config. Those land in a follow-up winner-integration change once benchmark results exist.

## Capabilities

### New Capabilities
- `external-matchmaking`: the contract for externally implemented matchmaking decisions — player and match-pool information flows out of Bricks, `ProposedMatchUpdate`s flow back, with immediacy rules, guardrail validation, and rejection semantics owned by Bricks.

### Modified Capabilities
- (none) — player-facing `matchmaking` behavior (enrollment, queue consumption, result delivery, leaver semantics) is unchanged by this change. The worker-delegation delta to `matchmaking` lands with the winner-integration follow-up.

## Impact

- Affected code: `api/proto/bricks/external/v1/*.proto` (new), `api/pkg/pb/bricks/external/v1/**` (generated), `api/pkg/pb/bricks/external/v1/gen.go` (new), `matchmaking/internal/worker/worker.go` (seam + dispatcher + guardrail), `matchmaking/cmd/matchmaking-worker/main.go` (seam wiring), new spike/benchmark packages under `matchmaking/`.
- Config: matchmaking gains an external-service address setting; empty means the seam is disabled and the local strategy remains in use.
- New dependencies: none expected (`bufconn` ships with `google.golang.org/grpc`).
- Systems: matchmaking worker process; a new service contract that Bricks consumes but does not deploy; no gateway or proto-breaking changes to existing v1 APIs (the external tree is new).