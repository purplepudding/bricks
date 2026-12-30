# Tasks

## 1. External allocator contract (API surface)

- [x] 1.1 Create `api/proto/bricks/external/v1/allocator/allocator.proto`: `ServerAllocatorService` with a unary `AllocateServer` RPC; `AllocateServerRequest { match_id, repeated PlayerInfo players }` (importing `PlayerInfo` from `bricks.external.v1.matchmaking`); `AllocateServerResponse { match_id, Server server }` with a contract-local `Server { name, address }`. Doc comments state the internal-network-only scope, the idempotency obligation (at most one server allocated per `match_id`), and failure expectations. Verify: `mage gen` regenerates cleanly and the generated service client plus mock files exist.
- [x] 1.2 Write the implementer guide `docs/external-server-allocation.md` — request/response semantics, the idempotency obligation, failure handling, and observability expectations (trace-context propagation, spans/metrics) — mirroring `docs/external-matchmaking.md`. Verify: every contract obligation in the proto doc comments appears in the guide; cross-references between the two guides resolve.
- [x] 1.3 Add a reference allocator implementation under `matchmaking/internal/external/` satisfying the generated server interface, for use by tests. Verify: `go test ./matchmaking/internal/external/...` passes against the bufconn harness.

## 2. Player-facing API and core types

- [x] 2.1 Extend `api/proto/bricks/v1/matchmaking/request_match.proto`: give the existing `Server` message an `address` field; add `Server server` to `MatchFound`; add a `MatchDissolved` variant to the `RequestMatchResponse` oneof (additive, backward-compatible). Verify: `mage gen` regenerates and `go build ./...` compiles all existing consumers.
- [x] 2.2 Add `Address` to `core.Server` and carry it through the bus publish/subscribe payload. Verify: `go test ./matchmaking/internal/core/...` passes, including the match-with-server round-trip assertion.

## 3. Allocation queue and dissolution events on the bus

- [x] 3.1 Extend `MatchmakingBus` with `EnqueueMatchAwaitingAllocation` / `DequeueMatchAwaitingAllocation`, implemented on `NATSBus` over a new JetStream stream (`matchmaking.allocation.*` subjects) with a real pull consumer for dequeue and the bus's existing JSON payload convention. Verify: bus tests cover enqueue→dequeue round-trip and idempotent stream creation; `go test ./matchmaking/internal/core/...` passes.
- [x] 3.2 Extend the bus match-delivery path with per-player dissolution events (publish + subscriber reception alongside match-found delivery). Verify: bus tests cover dissolution publish→subscribe round-trip.
- [x] 3.3 Update the in-memory bus fake used by worker tests with both new operations. Verify: existing worker and bus tests pass against the updated fake.

## 4. Worker: enqueue completed matches for allocation

- [x] 4.1 Add allocator wiring to `WorkerConfig` and `matchmaking/config/defaults.yaml` (allocator address; empty disables allocation). Verify: config load test passes and defaults document the new keys.
- [x] 4.2 In the worker's accept path, branch on allocation enabled: a completed match is enqueued onto the allocation queue and evicted from `openMatches` instead of being published; when disabled, publish directly as today. Verify: worker unit tests cover both modes (enqueued-not-published when enabled; publish-as-before when disabled) and pass.

## 5. Allocator worker

- [x] 5.1 Build the external allocator client seam — dial via `grpccli` with a `FromConn` constructor for tests/benchmarks, mirroring `NewDecider`/`NewDeciderFromConn` — including trace-context propagation and call-error metrics. Verify: unit tests exercise the shipped client path over bufconn against the reference allocator.
- [x] 5.2 Implement the allocator worker loop: dequeue → bounded-concurrency `AllocateServer` call → attach the returned server to the match → `PublishMatch`, keeping at most one in-flight allocation per match. Verify: unit tests cover successful allocation publishing to every seated player and no duplicate in-flight calls.
- [x] 5.3 Implement bounded retry and dissolution: allocator errors retry up to the cap; on exhaustion the match dissolves — every seated player is re-enqueued with a fresh `CreatedAt` and a dissolution event is emitted per player via the bus. Verify: unit tests cover retry-then-success and cap-exhaustion dissolution (players re-enqueued with fresh budgets, dissolution events emitted).
- [x] 5.4 Instrument the allocator path following the worker's observability patterns (span per allocation, metrics for allocations and errors). Verify: observability tests in the allocator package pass with export enabled and no-op with it disabled.

## 6. Player-facing delivery

- [x] 6.1 Update `grpcsvc.RequestMatch`: map allocated server information into `MatchFound`, and handle dissolution — send `MatchDissolved` and keep the stream open waiting for the player's next match. Verify: gRPC service tests cover MatchFound carrying the server and dissolution-then-rematch on a single stream.

## 7. Runtime wiring

- [x] 7.1 Add `cmd/allocator-worker` mirroring `cmd/matchmaking-worker` (config load, bus, allocator dial, run; exits without starting when no allocator address is configured). Verify: `go build ./matchmaking/cmd/allocator-worker` succeeds and `mage test` passes.
- [x] 7.2 Add deployment manifests under `matchmaking/deploy/k8s/` following the existing service pattern (config.env with `allocator_addr`, deployment, service, kustomization). Verify: `kustomize build` succeeds for the overlays that reference them.

## 8. Integration check

- [x] 8.1 Run the full verification pass: `go fmt ./...`, `go build ./...`, `go test ./matchmaking/...`, `mage test`; exercise both flows end-to-end over bufconn — full match → queued → allocated → published with server, and allocator failure → dissolve → players re-enqueued + signaled — noting that the players-queue dequeue/subscription stubs limit how far the flow runs outside fakes. Verify: all commands pass and the scripted scenarios demonstrate both flows.
- [x] 8.2 Update `docs/architecture.md` with the two-stage match-completion flow and the allocator contract, cross-referencing the implementer guide. Verify: the section reads coherently against the landed implementation.

## Workflow follow-up

- Archive the change once the project's review requirements are satisfied.
- Verify the archived result.
