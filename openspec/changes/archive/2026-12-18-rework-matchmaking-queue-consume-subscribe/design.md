# Design: rework-matchmaking-queue-consume-subscribe

## Context
See proposal.md - Why. The matchmaking service currently has stubbed core logic: `RequestMatch` never enqueues, `MakeMatch` is unimplemented, and the streaming RPC dead-ends on a never-filled channel. There is no queue, no separate consumer, and no subscription route back to players.

## Goals / Non-Goals

**Goals:**
- Collect players onto a NATS-backed queue — the queue message (identity, state `waiting`, enqueue time) is the player's persisted record; no separate store write.
- Run a separate `matchmaking-worker` process that consumes the queue, resolves each player's match (existing or new), and places players into matches atomically in Valkey.
- Push match results to players via per-player NATS subjects (`matchmaking.match.found.{playerID}`) and close the streaming RPC.
- Extract player identity from JWT metadata.
- Retain waiting players until their gRPC stream closes or a leaver timeout elapses; do not remove them on entry.
- Define a pluggable `MatchmakingBus` abstraction (NATSBus now, Valkey stub later for benchmarking).

**Non-Goals:**
- Implementing the Valkey bus fully (stub only).
- Changing the match size algorithm beyond the basic latency-grouping default.
- Server assignment logic (only the extensible `Server` object is added — currently a single `name` field).

## Decisions

### D1: NATS JetStream is the backing bus for both queue and subscription
Rationale: NATS JetStream already exists in the codebase (`lib/clients/natscli`) and is embedded in the monolith; distributed mode will get its own deployment. It provides atomic consumer dispatch (durable subscriptions) and push-based subscription, matching the three-piece requirement. A Valkey implementation can target the same `MatchmakingBus` interface later for benchmarking.
Alternatives: Valkey Streams (`XADD`/`XREADGROUP`) — would remove the NATS dependency but requires adding stream ops to `valkeycli` and is not yet present; list-based queue (current `valkeycli.Enqueue/Dequeue`) lacks consumer groups/ack. Decided against due to reliability and existing NATS investment.

### D2: Per-player subject strategy (`matchmaking.match.found.{playerID}`)
Rationale: Direct push to the enrolled player avoids fan-out and lets each client receive only its own match events. The worker publishes once per match; all players in the match subscribe to their own subject and receive the same result.
Alternatives: Broadcast subject with client-side filter — more complex, higher fan-out. Decided against.

### D3: Separate worker process (`matchmaking-worker`)
Rationale: Queue consumption and match placement are long-running, independent of the gRPC request path; a separate process scales independently and can be run with multiple replicas competing on the same JetStream consumer group for fair dispatch.
Alternatives: In-process goroutine — couples scaling to the gRPC server and complicates graceful shutdown. Decided against.

### D4: Leaver semantics via stream close + timeout
Rationale: Players remain on the queue until their streaming connection closes (client disconnect) or the configured leaver timeout (default 30s, patchiness 5s) elapses. Cleanup sweeps the queue — the source of truth for who is waiting — rather than a player store. This avoids removing players who are merely slow to check for results while allowing patchy networks to time out.
Alternatives: Remove on match entry — rejected; violates "stay until disconnect/timeout".

### D5: `MatchmakingBus` abstraction separates queue/subscription from match records
Rationale: The Valkey hash+FT-index store holds match records (match id, player list, timestamp); the bus holds the queue — and thus the players' records — and the subscription. Separating concerns lets the bus be swapped (NATS↔Valkey) without changing record storage.

### D6: Matchmaking is coalesced around `RequestMatch`
Rationale: `RequestMatch` is already the streaming entry point for matchmaking; a separate `FindMatch` endpoint duplicated that role. Match resolution (existing match or new match, including server assignment) is an internal worker strategy, and the server is modelled as an extensible `Server` object (currently `name` only) so fields can be added later without breaking callers.
Alternatives: keep a unary `FindMatch` RPC for external callers — rejected; the streaming RPC already carries the full flow end-to-end.

## Risks / Trade-offs

- [NATS deployment in distributed mode] → Mitigation: ensure a NATS JetStream deployment exists for the distributed overlay; document in deploy manifests.
- [JetStream ack semantics] → Mitigation: worker acknowledges after successful placement; retry on failure; use durable subscriptions.
- [Valkey bus stub incomplete] → Mitigation: stub compiles and is clearly marked as a placeholder; benchmarking deferred until implemented.
- [Player state race] → Mitigation: atomic transitions in Valkey (WATCH/MULTI or Lua) to prevent double-matching.

## Migration Plan
1. Add `MatchmakingBus` interface and `NATSBus` impl; wire into matchmaking service.
2. Implement enrollment (JWT extraction, enqueue) and streaming RPC awaiting match.
3. Implement worker: dequeue → resolve match → place → publish.
4. Keep `RequestMatch` as the sole matchmaking RPC; match resolution stays internal to the worker.
5. Add leaver timeout/cleanup.
6. Update config defaults and proto.
7. Run integration tests; benchmark NATS vs Valkey bus.

## Open Questions
- (none outstanding; all six exploration questions were resolved.)
