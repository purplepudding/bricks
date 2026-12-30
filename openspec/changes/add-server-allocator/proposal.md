# Proposal

## Why

Matches today complete with no game server: `PublishMatch` delivers `MatchFound` carrying only match id and players, so players have somewhere to be but nowhere to connect. The codebase already anticipates this gap — `core.Match.Server` is "zero value when unassigned", the external contract notes team index stays 0 "until a team or server allocator exists", and the gRPC service carries a TODO to "also wait for a server". An allocator component closes the loop: match completion becomes a two-stage flow (compose, then allocate), and server placement is delegated to an external service so deployments can plug in their own game-server infrastructure — mirroring how match resolution is already delegated via the external matchmaking contract.

## What Changes

- **New external API surface**: a standalone externally-implemented gRPC contract (`bricks.external.v1.allocator`) exposing a unary `AllocateServer` RPC — request carries match information, response carries the match with its allocated server endpoint. Follows the existing external-contract conventions (internal gRPC only, no HTTP annotations, reference implementation in-tree, generated mocks, implementer guide). The contract documents `match_id` as the allocation key and requires idempotent behavior, since allocation-queue delivery is at-least-once.
- **Allocation queue**: a full match is no longer published directly. It is evicted from the open-match pool and enqueued onto a durable "awaiting allocation" queue (JetStream-backed, consistent with the players queue).
- **Allocator worker**: a dedicated worker dequeues matches awaiting allocation, makes the unary call out to the external allocator endpoint, attaches the allocated server to the match, and publishes the match result to every seated player. It runs its own loop — deliberately not inside the serialized guardrail applier, whose validation must not stall on slow allocation calls.
- **Player-facing changes**: `MatchFound` gains the allocated server information (the v1 proto already defines an unused `Match` message with a `server` field to model it on); `core.Server` and the v1 `Server` message gain endpoint fields. When allocation ultimately fails, the match is dissolved and the seated players are returned to the matchmaking queue — a dedicated signal on the player's `RequestMatch` stream informs them, since a dissolve must not silently strand players on a stream that never delivers.
- **Failure semantics**: allocation attempts are bounded (mirroring the player retry cap); on exhaustion the match dissolves, players re-enter matchmaking with a fresh wait budget, and the stream signals the dissolve.
- **Graceful degradation**: when no allocator address is configured, the system publishes on full with no server set — preserving today's behavior, mirroring the decider seam's "empty address disables the seam" pattern.

## Capabilities

### New Capabilities

- `server-allocator`: the externally-implemented server allocation contract and its lifecycle — external `AllocateServer` surface, allocation queue, allocator worker, idempotency, bounded retries with match dissolution, degraded mode with no allocator configured, and contract documentation.

### Modified Capabilities

- `matchmaking`: the worker's match-completion flow changes (a full match enters the allocation queue instead of publishing directly when allocation is enabled); match results delivered to players carry the allocated server; a dedicated dissolution signal is delivered on the player's `RequestMatch` stream when a match dissolves; server assignment is delegated to the external allocator rather than being internal to the worker (still not player-facing).

## Impact

- **API**: new proto package `api/proto/bricks/external/v1/allocator/` (service, messages, generated code and mocks via `mage gen`); `api/proto/bricks/v1/matchmaking/request_match.proto` — `MatchFound` gains server data and a new dissolve signal on the `RequestMatchResponse` oneof (additive, backward-compatible).
- **Matchmaking subsystem**: `internal/core` — `Match`/`Server` extended with endpoint fields; `MatchmakingBus` extended with allocation-queue operations (new JetStream stream); `internal/worker` — publish path branches into enqueue-for-allocation; new allocator worker package and `cmd` entrypoint; `internal/grpcsvc` — stream handling for server data and dissolve; `config` — allocator address setting.
- **Prerequisite debt (not introduced by this change)**: `NATSBus.DequeuePlayer` and `SubscribeMatch` are stubs today; the allocation queue inherits the same gap, so real consumer/subscription plumbing must land for the flow to run end-to-end.
- **Docs**: new implementer guide for the allocator contract (alongside `docs/external-matchmaking.md`); architecture doc update.
