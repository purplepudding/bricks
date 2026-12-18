# Proposal: rework-matchmaking-queue-consume-subscribe

## Why
The matchmaking service today is a single gRPC server with stubbed core logic: `RequestMatch` never enqueues, never calls `MakeMatch`, and its streaming RPC dead-ends on a never-filled channel. There is no queue, no separate consumer, and no subscription route back to the player. Players are stored in Valkey hashes but matched via an unimplemented `MatchWithParameters`. This change reworks matchmaking into a three-piece system (collect onto a queue, consume and place into a match in a distributed store, push the result back to the player) with a pluggable NATS-backed bus so a Valkey implementation can be added later for benchmarking.

## What Changes
- **BREAKING**: `RequestMatch` semantics change from a stub to a real enqueue + async match flow; the streaming RPC now returns `AwaitingMatch` then delivers `MatchFound` (or a timeout/leaver event) via a per-player NATS subscription.
- New `MatchmakingBus` abstraction (`EnqueuePlayer`, `DequeuePlayer`, `PublishMatch`, `SubscribeMatch`) with an initial `NATSBus` implementation; a `ValkeyBus` stub is scaffolded for later benchmarking.
- New separate worker process (`matchmaking-worker`) that consumes from the queue, resolves the player's match (existing or new), places the player into the match in Valkey, and publishes the result.
- `RequestMatch` remains the sole matchmaking RPC — match resolution is internal to the worker, with no separate `FindMatch` endpoint.
- Player ID extracted from JWT metadata (previously generated client-side).
- Leaver semantics: players persist in `state=waiting` until their gRPC stream closes or a configurable timeout expires; no forced removal on entry.
- Extensible `Server` object (currently `name` only) added to the `Match` proto message, replacing the plain server identifier.
- Config additions for queue, match size, worker concurrency, NATS URL, and leaver/timeout durations.

## Capabilities
### New Capabilities
- `matchmaking`: core matchmaking behavior — collect players onto a queue, consume from the queue to form matches in a distributed store, and push match results back to players via a subscription route.

### Modified Capabilities
- (none)

## Impact
- Affected code: `matchmaking/internal/core/{matchmaker,player,bus}.go`, `matchmaking/internal/store/valkey.go`, `matchmaking/internal/grpcsvc/matchmaking.go`, `matchmaking/internal/worker/worker.go` (new), `matchmaking/cmd/matchmaking-worker/main.go` (new), `matchmaking/config/defaults.yaml`, `api/proto/bricks/v1/matchmaking/request_match.proto`.
- New dependencies: `github.com/nats-io/nats.go/jetstream` (via existing `lib/clients/natscli`).
- Systems: matchmaking gRPC service, a new worker process, NATS JetStream (monolith embeds it; distributed gets its own deployment), Valkey for match records.
