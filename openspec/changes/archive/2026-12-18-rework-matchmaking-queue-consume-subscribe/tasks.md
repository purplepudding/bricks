# Tasks

## 1. Bus abstraction

- [x] 1.1 Define the `MatchmakingBus` interface (`EnqueuePlayer`, `DequeuePlayer`, `PublishMatch`, `SubscribeMatch`) in `matchmaking/internal/core/bus.go` and verify the interface compiles against existing types
- [x] 1.2 Implement `NATSBus` using `lib/clients/natscli` (JetStream stream `matchmaking.players` for queue, subject `matchmaking.match.found.{playerID}` for subscription) and verify it compiles
- [x] 1.3 Scaffold `ValkeyBus` stub implementing the same interface (list-based queue + list-based subscription) as a compile-ready placeholder and verify it compiles

## 2. Enrollment and streaming RPC

- [x] 2.1 Extract player id from JWT metadata in `matchmaking/internal/grpcsvc/matchmaking.go` and verify a request without a player id returns INVALID_ARGUMENT
- [x] 2.2 Enqueue the player onto the bus in `RequestMatch` (the queue record is the player's persisted state), then return `AwaitingMatch` on the streaming RPC; verify the player appears in the queue
- [x] 2.3 Wire the bus into `matchmaking/service/service.go` (inject `MatchmakingBus`) and verify `mage test ./matchmaking/...` passes

## 3. Single matchmaking RPC and server object

- [x] 3.1 Coalesce matchmaking around `RequestMatch`: remove the `FindMatch` RPC/`MatchService` and keep match resolution internal to the worker; verify compilation
- [x] 3.2 Replace the plain server identifier with an extensible `Server` object (`name` field) in the `Match` proto message and core types; verify proto regen

## 4. Worker process

- [x] 4.1 Create `matchmaking/internal/worker/worker.go` implementing the consume→resolve→place→publish loop and verify it compiles
- [x] 4.2 Create `matchmaking/cmd/matchmaking-worker/main.go` entrypoint wiring config and bus; verify `mage dev matchmaking` builds

## 5. Subscription and leaver semantics

- [x] 5.1 Implement per-player NATS subscription in the streaming RPC: on match result publish to `matchmaking.match.found.{playerID}` and deliver `MatchFound`, then close the stream; verify the player receives the result
- [x] 5.2 Implement leaver cleanup: remove waiting players on stream close and on leaver timeout (default 30s, patchiness 5s); verify a disconnected player is removed

## 6. Config and proto

- [x] 6.1 Add queue, match size, worker concurrency, NATS URL, and leaver/timeout config to `matchmaking/config/defaults.yaml` and verify the YAML loads
- [x] 6.2 Add extensible `Server` object (currently `name` only) to the `Match` message and verify proto regen

## 7. Tests

- [x] 7.1 Update `matchmaking/internal/test/matchmaking_test.go` expectations (currently expects MatchFound but implementation dead-ends) and verify integration tests pass
- [x] 7.2 Add worker and bus tests (NATSBus publish/subscribe, ValkeyBus stub compile) and verify `mage test ./...` passes
