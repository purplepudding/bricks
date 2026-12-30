# Design: integrate-external-matchmaking-a1

## Context

See proposal.md - Why. Current state that shapes the approach:

- The spike change `add-external-matchmaking-api` is complete and implemented: four candidate service shapes (A1/A2/B/C) in `api/proto/bricks/external/v1/`, reference servers in `matchmaking/internal/external/`, decider adapters + fleet harness in `matchmaking/internal/benchmark/`, and a worker seam (`MatchDecider`) with guardrail and concurrent dispatcher in `matchmaking/internal/worker/`. Benchmark evidence is recorded in that change's `benchmark-results.md`; the winner (A1) is recorded in its `design.md` Outcome.
- The production decider (`matchmaking/internal/worker/decider.go`) speaks **A2** (`SubmitPlayerWithPool`) — the seam is shaped for per-player resolution but was wired to the piggyback shape during the spike, and it dials with a raw `grpc.NewClient` (no tracing, no trace-context propagation, no gRPC metrics).
- The matchmaking worker process has **no observability wiring**: `matchmaking/cmd/matchmaking-worker/main.go` never calls `EnableExport`. The repo's OTel infrastructure (`lib/observability.EnableExport`, the instrumented dial in `lib/clients/grpccli`, and the `lib/microservice` launcher pattern) is used by the gRPC services but not by the worker.
- The benchmark's `a1Decider` (`matchmaking/internal/benchmark/deciders.go`) already implements the A1 client lifecycle — stream open, pool push per version, `SubmitPlayer` per decision — and is the reference for the production decider.
- The config already carries `observabilityEnabled: true` and `external_addr: ""` in `matchmaking/config/defaults.yaml`; no new config keys are needed.
- The external proto tree is new and unreleased — pruning and renaming breaks nothing outside the repo.

## Goals / Non-Goals

**Goals:**
- One external contract, implemented and documented end to end: A1's `SubmitPlayer` + `SyncPool` under a final service name, with a production decider that exercises the full stream lifecycle (open, push, gap-resync, reconnect).
- Observability that answers the operational questions the benchmark asked: traces showing the data going out and back on each decision, propagated trace context into the external service, and metrics for matched rate, time-to-match, rejections by reason, call errors, and pool version lag.
- Documentation an external implementer can build against without reading Bricks source.
- The benchmark rig keeps measuring the code path that ships, so post-merge fleet numbers stay meaningful.

**Non-Goals:**
- Deploying or operating the external service (Bricks consumes the contract only).
- Early-publishing partial matches after a match-age timeout (stranded-tail remedy — spike follow-up).
- Guardrail map lifecycle in the long-running worker (`seated`/`retries` accumulation — spike follow-up).
- Dispatcher-concurrency sizing against the service's stale window (spike follow-up).
- Auth/TLS on the external dial — same internal-network trust assumption as every other internal gRPC dial in the repo.

## Decisions

### D1: Keep A1's shape as-is; rename to reflect the wire pattern
The benchmark selected A1 on throughput, tail latency, collision rate, and stream healing. This change changes no RPC semantics — it removes the other shapes and renames `ExternalMatchmakingA1Service` → `ExternalMatchmakingSyncedPoolService`, a name that reflects the pattern (unary request/response `SubmitPlayer` calls against a shared pool kept fresh by the client-streaming `SyncPool` RPC) and keeps spike nomenclature out of the public API. Alternative considered: renumbering messages to drop the `A1` infix everywhere — rejected as churn with no consumer benefit; message names (`SubmitPlayerRequest`, `SyncPoolRequest`, `MatchPool`, …) are already shape-neutral. The plan text continues to use "A1" as shorthand for the winning shape.

### D2: Prune by deletion, then regenerate
Delete the A2/B/C services and their request/response messages from the proto, delete the A2/B/C reference servers, and delete the benchmark's `a2Decider`/`bDecider`/`cDecider` adapters. Regenerate pb, swagger, and mocks (`buf generate`, `mage gen`). The shared `PoolMatchmaker` decision core and the A1 server stay — they are the canonical reference implementation the docs point to. Alternative considered: keep all four shapes behind a config switch — rejected; the spike's Outcome is recorded evidence, and four shapes are four sets of semantics to document and maintain.

### D3: Promote the benchmark's A1 adapter to the production decider
`externalDecider` (A2) is replaced by an A1 decider in `matchmaking/internal/worker`, built from the benchmark's `a1Decider` with lifecycle hardening:
- **Construction**: dial via `grpccli.New` (gets OTel tracing, W3C `TraceContext` propagation, and gRPC stats metrics for free); open the `SyncPool` stream; return an error if the stream can't be opened (worker startup fails loudly rather than silently degrading).
- **Pool push**: the worker's existing `refreshPool` seam pushes each accepted-pool version on the stream (immediacy obligation preserved); a failed send marks the stream broken.
- **Reconnect + resync**: on stream break, the decider reconnects with backoff and re-pushes the current pool once. Versions are monotonic, so the service detects any gap and resync is self-healing; no per-push ack tracking client-side.
- **Decide**: one `SubmitPlayer` per decision, on the caller's context so cancellation and deadlines propagate.
- **Benchmark reuse**: the decider constructor takes an injected dial function (or `*grpc.ClientConn`) so the fleet harness runs the *same* client code that ships — the rig measures the production path, not a parallel copy.

### D4: Tracing — one span per decision, payload as attributes/events
The worker gets a tracer (from `EnableExport`, see D6) and instruments `handleDecision`'s flow:
- **Decision span** (`matchmaking.decide`): player id, pool version at decision time, outcome (`accepted` / `rejected:<reason>` / `error`), and on acceptance the proposed match id. External delegation runs as a child span (`matchmaking.external.submit`) via the decider.
- **Payload data**: the spec requires the trace to record what goes out and comes back. Player `PlayerInfo` fields (id, region, latency, queued-at — the read-only contract payload) go on the submit span as attributes; the proposal's match id and placement count come back as span events/attributes. Player `Address` is deliberately *not* recorded — it's a contact string, and id/region/latency carry the diagnostic value.
- **Trace-context propagation**: `grpccli`'s dial installs the W3C `TraceContext` propagator, so `SubmitPlayer` and `SyncPool` calls carry the worker's context and the external service's spans join the same trace — no extra code.
- **Sync stream**: each pool push is recorded on the stream's span (`matchmaking.pool.sync`) with the version pushed; stream breaks/reconnects are recorded as span events on the long-lived stream context.
- **Failure isolation**: a failed call is recorded on the span (`record error` + status) and the worker keeps tracing subsequent decisions — spans are created per decision, never shared state.

### D5: Metrics — the benchmark's questions, answered in production
One meter (from `EnableExport`), instruments registered at construction, all namespaced `bricks.matchmaking.`:

| Instrument | Type | Tags | Answers |
|---|---|---|---|
| `players.matched` | Counter | — | matched/sec (rate over the counter) |
| `time_to_match` | Histogram (ms) | — | enqueue→publish latency, p50/p95/p99 |
| `guardrail.rejections` | Counter | `reason` | rejection mix (membership/capacity/collision/…) |
| `external.call_errors` | Counter | `rpc` | submit/sync failure rate |
| `pool.version_lag` | Histogram | — | external view staleness at decision time |
| `decision.duration` | Histogram (ms) | — | decider round-trip latency |

Per-player request/byte traffic is already covered by `grpccli`'s gRPC stats instrumentation — not re-implemented. The worker's existing `rejections map[string]int64` (used by the harness) stays as the in-process source; the counter mirrors it at the same increment point. Pool version lag = worker's current version − the version the decider last pushed; recorded at decision time (zero when the local strategy runs).

### D6: Export gated by existing config, following the launcher pattern
`matchmaking-worker/main.go` calls `observability.EnableExport("matchmaking-worker", version)` when `cfg.ObservabilityEnabled` is true, exactly as `lib/microservice.Launcher` does for the gRPC services; when false, nothing is installed and `otel.GetTracerProvider()`/`GetMeterProvider()` return no-op providers — the instrumentation code paths run unconditionally and cost nothing when disabled. Alternative considered: build exporters only when the external seam is active — rejected; local-strategy tracing/metrics are wanted too, and the config flag is the repo's existing switch.

### D7: Implementer guide as a repo doc, proto comments as the API surface
`docs/external-matchmaking.md` is the implementer-facing document: contract overview, `SubmitPlayer` semantics (immediacy obligation, one proposal per player), `SyncPool` lifecycle (open → apply snapshots by monotonic version → gap detection → reconnect + resync), Bricks-side validation (membership, capacity, in-flight collision) and what rejection means for the player, failure handling, and observability expectations (propagate incoming trace context; emit decision spans and metrics). Proto doc comments are tightened to state the same obligations tersely and point to the guide. A pointer is added to `docs/architecture.md`. Alternative considered: generate docs from proto only — rejected; lifecycle and validation semantics don't fit in comments.

## Risks / Trade-offs

- **[Stream break causes a resync storm on external-service restart]** → Reconnect uses backoff and resync pushes the *current* pool exactly once (not per missed version); monotonic versions make one push sufficient. Bounded by construction.
- **[Payload attributes bloat spans / leak contact info]** → Only contract read-only fields (id, region, latency, queued-at) and proposal ids are recorded; `Address` is excluded; attribute values are bounded (no placement lists, just counts + match id).
- **[Pool version lag metric is misleading when the local strategy runs]** → Recorded as zero explicitly (documented in the guide); the metric is only meaningful with the external seam active.
- **[Trimming the benchmark loses A2/B/C comparison ability]** → The comparison is preserved as recorded evidence (`benchmark-results.md` in the spike change); the rig's job post-merge is regression/load on the shipped path, which it now measures more faithfully (D3).
- **[Renaming the proto breaks in-tree imports]** → Single mechanical pass: regenerate + update the few referencing files (worker decider, benchmark, reference servers) in the same commit; `go build ./...` catches stragglers.
- **[Worker observability adds per-decision overhead]** → Spans/metrics are batched by the SDK exporters; attribute writes are small; the benchmark rig (D3) re-measures the shipped path, so any regression shows up there before production.

## Migration Plan

In-tree prototype only; no external consumers, no data migration, no deploy coordination. Sequence within the single change:

1. Prune + rename the proto; `buf generate` + `mage gen` (pb, swagger, mocks).
2. Rewrite the worker decider to the A1 lifecycle with the instrumented dial (D3); update `matchmaking/internal/external/` to A1-only.
3. Wire observability: `EnableExport` gating in the worker main (D6), decision/submit/sync spans and metrics in the worker + decider (D4/D5).
4. Trim the benchmark harness/runner to A1-only against the production decider path; re-run the A1 fleet profile once as a sanity check that numbers are in the recorded range.
5. Write `docs/external-matchmaking.md`, tighten proto comments, add the architecture-doc pointer.
6. `go fmt`, `go build ./...`, `go test ./...`, `mage integrationTest matchmaking` (where the seam is exercised).

Rollback: `git revert` of the single change — nothing outside the repo depends on the renamed contract, and no persisted state references it.

## Open Questions

- Exporter destination (OTLP endpoint vs. whatever `autoexport` picks up from the environment) — the launcher pattern already answers this for the services; the worker inherits it. No spec impact.
- Exact histogram bucket boundaries for `time_to_match` and `decision.duration` — pick from the benchmark's observed distributions during implementation; no spec impact.
- Whether the A1 reference server should also emit its own spans/metrics as a doc example — nice-to-have; the guide's expectations section covers what implementers must do regardless.
