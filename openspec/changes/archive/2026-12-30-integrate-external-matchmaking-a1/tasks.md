# Tasks

## 1. Contract convergence (proto prune + rename + regen)

- [x] 1.1 Prune `api/proto/bricks/external/v1/matchmaking/matchmaking.proto` to a single service: remove A2/B/C services and their request/response messages; rename `ExternalMatchmakingA1Service` → `ExternalMatchmakingSyncedPoolService`; tighten doc comments to state the immediacy, version-monotonicity, resync, and validation obligations tersely with a pointer to the implementer guide. Verify: `buf lint` passes and the file defines exactly one service with `SubmitPlayer` (unary) and `SyncPool` (client-streaming).
- [x] 1.2 Regenerate pb, swagger, and mocks. Verify: `buf generate` and `mage gen` complete; `go build ./...` passes after updating the referencing files (worker decider, benchmark, reference servers) to the new names; no `A1Service`/`A2Service`/`BService`/`CService` identifiers remain in the tree (`grep -r` clean).

## 2. Production A1 decider

- [x] 2.1 Replace the A2 `externalDecider` in `matchmaking/internal/worker/decider.go` with the A1 decider built on the benchmark's adapter pattern: dial via `grpccli.New`, open the `SyncPool` stream at construction (fail loudly if it can't open), push each pool version on the stream, one `SubmitPlayer` per decision on the caller's context. Constructor accepts an injected dial function/conn so the benchmark can reuse it. Verify: unit test with a mock/bufnet A1 server covers submit→proposal, pool push on version advance, and startup failure when the stream can't open (`go test ./matchmaking/...`).
- [x] 2.2 Add stream-break handling: on failed push or recv, reconnect with backoff and re-push the current pool exactly once (self-healing via monotonic versions). Verify: test that breaks the stream mid-run (server restart on bufnet) and asserts the decider recovers and the service's view resumes at the latest version.
- [x] 2.3 Update `matchmaking/internal/external/servers.go` to A1-only: remove A2/B/C reference servers, keep `PoolMatchmaker` and the A1 server; fix up `servers_test.go`. Verify: `go test ./matchmaking/internal/external/...` passes.

## 3. Worker observability

- [x] 3.1 Gate OTel export in `matchmaking/cmd/matchmaking-worker/main.go` on `cfg.ObservabilityEnabled` following the `lib/microservice` launcher pattern (`EnableExport` with service name + version); pass tracer/meter through to the worker and decider. Verify: worker starts and runs with the flag both true and false (`BRICKS_OBSERVABILITYENABLED` env override), no panic in either mode.
- [x] 3.2 Instrument decisions: `matchmaking.decide` span per decision recording player id, pool version, and outcome (accepted / rejected:<reason> / error); child span for external submission recording PlayerInfo fields out (id, region, latency, queued-at — no Address) and proposal match id/placement count back; errors recorded without breaking subsequent tracing. Verify: with an in-process collector or exported pipeline, a decision produces the span with expected attributes; test asserts span presence/outcome.
- [x] 3.3 Instrument the sync stream: record each pool push (version) on the stream span; record break/reconnect as span events. Verify: test asserts a push span per accepted pool update with the right version.
- [x] 3.4 Register the six metrics (D5 table): `players.matched` counter, `time_to_match` histogram (enqueue→publish), `guardrail.rejections` counter by reason (mirror the existing map's increment point), `external.call_errors` counter by rpc, `pool.version_lag` histogram at decision time, `decision.duration` histogram. Verify: test reads back counter/histogram values after a simulated match cycle (publish → matched+1, time recorded; rejection → counter with reason; lag recorded when external seam active).
- [x] 3.5 Confirm trace-context propagation: `SubmitPlayer`/`SyncPool` calls carry the worker's W3C context via the `grpccli` dial. Verify: test with a stub external server asserting incoming traceparent metadata on both RPCs.

## 4. Benchmark harness trim (A1-only)

- [x] 4.1 Delete `a2Decider`/`bDecider`/`cDecider` from `matchmaking/internal/benchmark/deciders.go`; rewire the fleet harness/runner to build deciders through the production decider constructor (injected conn), keeping the fleet core (N instances, shared queue, common pool). Verify: `go build ./matchmaking/cmd/external-benchmark/...` passes; harness test passes.
- [x] 4.2 Re-run one A1 fleet profile as a sanity check and note the result. Verify: recorded numbers fall within the A1 range from the spike's `benchmark-results.md` (collision rate ~0.03–0.06 under delay profiles); output captured in the change directory or commit message.

## 5. Implementer documentation

- [x] 5.1 Write `docs/external-matchmaking.md`: contract overview, `SubmitPlayer` semantics (immediacy obligation, one proposal per player), `SyncPool` lifecycle (open → apply by monotonic version → gap detection → reconnect + resync), Bricks validation (membership, capacity, in-flight collision) and rejection meaning, failure handling, observability expectations (propagate trace context; emit decision spans and metrics). Verify: doc covers every lifecycle/failure/validation point listed in the `external-matchmaking` spec delta's documentation requirement.
- [x] 5.2 Add a pointer to the guide from `docs/architecture.md`. Verify: link resolves and the architecture doc references external matchmaking.

## 6. Verification

- [x] 6.1 Full-repo checks: `go fmt ./...`, `go build ./...`, `go test ./...`. Verify: all pass.
- [x] 6.2 Integration suite: `mage integrationTest matchmaking`. Verify: passes with the seam exercised (external_addr set in the integration config or harness).
- [x] 6.3 Spec-delta validation: `openspec validate integrate-external-matchmaking-a1 --strict`. Verify: passes.

## Workflow follow-up

- `add-external-matchmaking-api` was archived 2026-12-29 — the prerequisite for this change's MODIFIED delta (`external-matchmaking` exists in `openspec/specs/`) is satisfied; no further action.
- After this change's implementation, archive it via `openspec archive` once verified.
- Opened follow-ups from the spike (not folded in): stranded-tail remedy (early partial-match publish), guardrail map lifecycle in the long-running worker, dispatcher-concurrency sizing against the service's stale window.
