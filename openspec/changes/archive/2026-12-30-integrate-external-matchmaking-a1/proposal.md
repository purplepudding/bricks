# Proposal: integrate-external-matchmaking-a1

## Why

The spike change `add-external-matchmaking-api` benchmarked four candidate wire patterns for the external matchmaking contract, and the evidence (benchmark-results.md, Profiles 4–6) selected **A1** — unary `SubmitPlayer` + client-streaming `SyncPool` — as the design to use: under realistic decision latency it leads on throughput and tail latency (its pool view stays fresh via a separate sync stream, so fleet seat-collision rates run 0.03–0.06 vs 0.66–0.70 for pool-carried-in-request patterns), its stream heals on break where C's session fails every in-flight submission, and its implementer burden is mid-pack. This change converges the spike-era prototype tree onto that single contract and closes the two gaps the spike exposed: there is no documentation sufficient for an external implementer to build the contract independently, and the external-call path has no observability — the matchmaking worker process carries zero OTel wiring today, so decisions and external calls produce no traces or metrics.

## What Changes

- **BREAKING** (in-tree prototype only; no external consumers — the tree is new and unreleased): prune `api/proto/bricks/external/v1/` to a single service — remove the A2, B and C services and their request/response messages; rename `ExternalMatchmakingA1Service` → `ExternalMatchmakingSyncedPoolService` — the final name reflects the wire pattern (unary request/response submissions against a pool synchronized by the streaming RPC); regenerate pb, swagger and mocks (`buf generate`, `mage gen`).
- Remove the A2/B/C reference servers (`matchmaking/internal/external/`) and the worker-side decider adapters (`matchmaking/internal/benchmark/deciders.go`); keep the shared `PoolMatchmaker` decision core and the A1 server as the canonical reference implementation — the example the implementer guide points to.
- Trim the benchmark harness and runner to A1-only fleet runs — kept as the load/regression rig for the production decider path (fleet core: N independent matchmaker instances, one shared queue, one common match pool).
- Production decider wiring: replace the A2-shaped `externalDecider` with an A1 decider — `SyncPool` stream opened at construction, pool snapshots pushed on version advance, reconnect + full resync on stream break (monotonic versions make resync self-healing), `SubmitPlayer` per decision; dialed through `lib/clients/grpccli` so calls are instrumented.
- Worker observability: enable OTel export in `matchmaking-worker` gated by the existing `observabilityEnabled` config (the worker config already carries it; the worker just never honored it); one span per decision recording the data going out (player fields, pool version/size) and coming back (proposal match id/placements, outcome); W3C trace context propagated on `SubmitPlayer`/`SyncPool` so the external service's spans join the worker's trace; pool-sync pushes recorded on the stream span.
- Metrics for the investigation's key numbers: players matched counter (→ matched/sec), time-to-match histogram (enqueue→publish, p50/p95/p99), guardrail rejections counter by reason, external-call errors, pool version lag at decision time, and decision latency; per-player request/byte traffic is covered by the gRPC stats instrumentation already in `lib/clients/grpccli`.
- Documentation: new implementer guide `docs/external-matchmaking.md` covering contract semantics, stream lifecycle (open / apply / gap-resync / reconnect), the immediacy obligation, staleness + guardrail validation behavior, failure handling, and observability expectations; tighten the proto doc comments to match; pointer from `docs/architecture.md`.
- Out of scope: early-publishing partial matches after a match-age timeout (the stranded-tail remedy), guardrail map cleanup in the long-running worker (`seated`/`retries` accumulate for the run's lifetime), and dispatcher-concurrency sizing against the service's stale window — noted follow-ups from the spike change; external-service deployment (Bricks consumes the contract, does not deploy it).

## Capabilities

### New Capabilities

(none)

### Modified Capabilities

- `external-matchmaking`: the contract converges to a single service shape — unary `SubmitPlayer` + client-streaming `SyncPool` under the name `ExternalMatchmakingSyncedPoolService`; the delegation scenarios update to the A1 flow (the pool travels on the sync stream, not piggybacked on each submission); the documentation requirement broadens to cover independent implementation (lifecycle, resync, validation, failure semantics). *The capability materialized in `openspec/specs/` when `add-external-matchmaking-api` was archived (2026-12-29); this change's MODIFIED requirements apply against it.*
- `matchmaking`: worker observability — match decisions, including external-service calls, are traced with the payload data recorded, and key matchmaking metrics are exported (matched rate, time-to-match, rejections by reason, call errors, pool version lag).

## Impact

- Affected code: `api/proto/bricks/external/v1/matchmaking/matchmaking.proto` (prune + rename), `api/pkg/pb/bricks/external/v1/**` + mock package (regenerated), `matchmaking/internal/external/servers.go` (A2/B/C removed), `matchmaking/internal/benchmark/**` and `matchmaking/cmd/external-benchmark/` (trimmed to A1), `matchmaking/internal/worker/decider.go` (A1 decider, instrumented dial), `matchmaking/internal/worker/worker.go` (tracing/metrics instrumentation points), `matchmaking/cmd/matchmaking-worker/main.go` (observability enablement), `docs/external-matchmaking.md` (new), `docs/architecture.md` (pointer).
- Config: none new — `external_addr` already exists and `observabilityEnabled` is already in the matchmaking config defaults; the worker gains the ability to honor it.
- New dependencies: none — the OTel SDK/exporters and gRPC OTel instrumentation are already in `go.mod` and wired through `lib/observability` and `lib/clients/grpccli`.
- Systems: the matchmaking worker process gains tracing and metrics export; the external contract tree shrinks to a single service (breaking for the in-tree prototype; no external consumers yet).