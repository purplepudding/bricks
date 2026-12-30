# Design

## Context

See proposal.md — Why. Today the matchmaking worker publishes a match the instant it reaches `match_size`, with no server attached: `core.Match.Server` exists but is always zero, `MatchFound` carries only match id and players, and the gRPC service has an open TODO to "also wait for a server". The subsystem already has the two patterns this change extends:

- **External contract delegation** (`MatchDecider` seam, `bricks.external.v1.matchmaking`): an externally-implemented gRPC contract, enabled by config address, degraded gracefully when unset, with a reference implementation in-tree, generated mocks (`mage gen`), and an implementer guide in `docs/`.
- **Bus-transported queues** (`MatchmakingBus` over NATS JetStream): the players queue is a JetStream stream; matches publish to per-player subjects.

Constraints that shape the approach:

- `NATSBus.DequeuePlayer` and `SubscribeMatch` are stubs today — the queue and delivery plumbing is placeholder territory, so the allocation queue inherits the same gap (prerequisite debt, not introduced here).
- The worker's decision application (`applyResults`) is serialized so guardrail state stays consistent; any slow external call added there would stall match decisions.
- Fleet deployments share a `SharedMatchPool` across worker instances; match state (partial rosters) lives in worker memory and the pool, not a durable store.
- The external matchmaking contract has an "immediacy obligation" (respond the instant a decision is made) that does not fit allocation, which may be slow and queue-driven.

## Goals / Non-Goals

**Goals:**

- A standalone, externally-implemented allocation contract (unary) that third parties can implement independently of match composition.
- Full matches queue durably for allocation and publish with server information once allocated; every seated player receives the result.
- Bounded allocation retries; on exhaustion the match dissolves and players return to matchmaking, informed on their request stream.
- Zero behavior change when no allocator is configured (graceful degradation, mirroring the decider seam).

**Non-Goals:**

- Implementing or operating any game-server infrastructure — Bricks only requests an endpoint; placement policy is entirely the external service's concern.
- Team assignment (`team_index` stays 0), server lifecycle management (teardown, health, reuse), or capacity-aware scheduling on the Bricks side.
- Filling the `NATSBus` dequeue/subscription stubs beyond what the allocation queue minimally requires (existing debt; the allocation path reuses whatever consumer plumbing lands).
- Durable persistence of partial (unfilled) matches across restarts — unchanged from today.

## Decisions

### D1: Standalone contract package, not a new RPC on the matchmaking service

`bricks.external.v1.allocator` defines `ServerAllocatorService` with a single unary `AllocateServer` RPC.

*Why over alternatives:* adding an RPC to `ExternalMatchmakingSyncedPoolService` would couple match composition to server placement, inherit that contract's immediacy obligation (wrong fit for queue-driven allocation), and force implementers to build both sides. A separate package follows the existing `bricks.external.v1.<domain>` convention and lets a deployment implement allocation alone. Trade-off: implementers doing both integrate two contracts — accepted, the implementer guides cross-reference each other.

### D2: Contract shape — match information in, server endpoint out

```
AllocateServerRequest  { match_id, repeated PlayerInfo players }
AllocateServerResponse { match_id, Server server }   // echo + endpoint
```

- **Reuse `PlayerInfo`** from `bricks.external.v1.matchmaking` via a proto import: one player payload definition, consistent fields (id, address, latency, region, queued_at), and the allocator can place servers by region/latency. Alternative — an allocator-owned player shape — duplicates the definition for no gain.
- **`Server` gains an endpoint field** (`address` alongside `name`), in both the proto and `core.Server`; both were explicitly designed to grow ("address, region, capacity, ... can be added later"). Region/capacity fields are deferred until a real allocator needs them (Open Questions).
- **The response echoes `match_id`**: cheap defense so the worker verifies the response answers the allocation it issued, and it makes the idempotency key explicit on both sides of the wire.
- **No match roster in the response**: Bricks holds the authoritative roster; the allocator returns placement, not state.

### D3: Allocation queue — new JetStream stream, `MatchmakingBus` extended

A new stream (subject `matchmaking.allocation.*`, mirroring `matchmaking-players` conventions) carries full matches awaiting allocation, serialized the same way the bus already JSON-marshals players and matches. `MatchmakingBus` gains `EnqueueMatchAwaitingAllocation` / `DequeueMatchAwaitingAllocation`.

*Why over alternatives:* in-memory queue loses queued matches on restart (players are actively waiting — unacceptable) and doesn't work across fleet workers; a Valkey list works but diverges from the established queue pattern for no benefit. Extending `MatchmakingBus` rather than adding a separate `AllocationQueue` interface keeps one wiring seam — the allocator worker needs bus operations that already exist (publish, re-enqueue) plus the new dequeue.

*Idempotency:* JetStream delivery is at-least-once, so the contract obliges implementations to allocate at most one server per `match_id` (documented obligation, mirroring how the matchmaking contract documents immediacy). Bricks-side, the allocator worker keeps one in-flight allocation per match so it never issues duplicate calls itself.

### D4: Allocator worker — dedicated loop, own binary

A worker package mirroring `internal/worker` patterns (bounded in-flight allocations, OTel spans/metrics in the same style) with a `cmd/allocator-worker` entrypoint, mirroring `matchmaking-worker`. Loop: dequeue → unary `AllocateServer` → attach server → `PublishMatch`.

*Why over alternatives:* running allocation inside the matchmaking worker's `applyResults` would stall the serialized guardrail applier on slow external calls (the exact hazard the decider seam avoids by bounding concurrency); a goroutine inside `matchmaking-worker` shares a failure domain and deploy cadence. A separate binary gives independent scaling and crash isolation, consistent with the repo's microservice pattern; the monolith can bundle it later.

The allocator worker publishes directly via the bus — the matchmaking worker does not learn about allocation outcomes (no callback channel to build or keep consistent).

### D5: Worker integration — enqueue on completion, evict from fillable pool

When `mergeAndSeatLocked` reports a match just completed and allocation is enabled, the worker enqueues it for allocation instead of publishing, and evicts it from its local `openMatches` registry at that point (today eviction happens at publish). The `SharedMatchPool` retains completed matches — unchanged: full matches staying visible lets stale proposals see "no room", and the external `PoolMatchmaker` already skips full matches in snapshots, so an awaiting-allocation match is never offered as fillable.

### D6: Degraded mode — empty `allocator_addr` publishes as today

`allocator_addr` empty → worker publishes on full with zero-value `Server`, exactly today's behavior; the allocator worker is not started. Mirrors `external_addr`'s "empty disables the seam" pattern and keeps dev/test flows and the monolith unchanged. Config additions: `allocator_addr`, `allocator_concurrency`; the retry cap mirrors the worker's existing `defaultMaxRetries` semantics (constant default, config knob later if needed).

### D7: Dissolution — re-enqueue with fresh budget, signal on the open stream

On retry exhaustion the match dissolves: every seated player is re-enqueued via `EnqueuePlayer` with a **fresh `CreatedAt`** (the original wait was already consumed; leaver cleanup is `CreatedAt`-based, so re-enqueueing with the old timestamp would immediately evict them), and each player's `RequestMatch` stream receives a new oneof variant `MatchDissolved` on `RequestMatchResponse`.

The stream **stays open** after the signal: players are back in the queue and the existing per-player subscription delivers their next match automatically — no client reconnect logic required, and it matches the stream's "you'll be told when matched" design. The grpcsvc select loop continues waiting instead of returning after the signal.

*Why over alternatives:* closing the stream with an error pushes reconnect complexity onto clients; silently re-enqueueing strands players on a stream that never resolves (the exact failure the user flagged). A dedicated message was the confirmed choice.

## Risks / Trade-offs

- **[Bus stubs block end-to-end exercise]** `NATSBus.DequeuePlayer`/`SubscribeMatch` are placeholders; the allocation flow can't run for real until consumer/subscription plumbing lands. → Mitigation: tasks implement the allocation-queue operations against the real JetStream consumer API (same work the players queue needs anyway), and unit tests cover the worker/allocator logic against in-memory bus fakes.
- **[Allocate-then-dissolve churn]** If the allocator is down, players cycle match → dissolve → requeue → match, consuming retry budgets and server-side allocation attempts. → Mitigation: bounded retries per match dissolve the match quickly; the allocator's idempotency obligation caps duplicate server claims; allocator outage is visible via `external.call_errors`-style metrics and the dissolution signal.
- **[Unbounded allocation latency]** No per-call deadline exists (mirroring the matchmaking contract); a hanging allocator holds allocations in flight and extends player stream waits indefinitely. → Mitigation: the contract's implementer guide tells implementers to bound their own work and prefer timely errors; in-flight allocation count is observable. Deadline policy deferred (Open Questions).
- **[Partial-match state is still in-memory]** Worker restart loses partially filled matches (players already seated in them are stranded until leaver cleanup) — unchanged from today, but the two-stage flow lengthens the window. → Mitigation: out of scope (Non-Goal); the durable allocation queue covers the new stage. Noted for a future change.
- **[Proto surface grows]** `MatchFound` gains server data and a new oneof variant — additive and backward-compatible, but clients that switch exhaustively on the oneof need updating. → Mitigation: additive variants are the established evolution path for this stream; documented in the API change notes.

## Migration Plan

1. Land API first: allocator proto package + v1 `MatchFound`/dissolve variants, regenerate (`mage gen`), mocks.
2. Land bus allocation-queue operations + worker enqueue-on-completion branch (degraded mode keeps behavior identical when `allocator_addr` is empty).
3. Land allocator worker + `cmd/allocator-worker` + k8s manifests following the matchmaking-worker pattern.
4. Rollout is config-gated: deploy with `allocator_addr` empty first (zero behavior change), then set it to enable allocation. Rollback = unset `allocator_addr`; queued matches drain or are abandoned safely (players' streams keep waiting; leaver semantics unaffected since seated players are off the players queue).

## Open Questions

- **Server endpoint fields beyond `name` + `address`** (region, capacity, TLS): the struct is explicitly extensible; fields get added when a real allocator implementation needs them.
- **Allocation deadline policy**: whether Bricks imposes a per-call deadline once real allocators exist (today: none, mirroring the matchmaking contract).
- **Monolith bundling**: whether `allocator-worker` joins the monolith artifact or stays a separate deployment — decide with the next monolith packaging pass.
