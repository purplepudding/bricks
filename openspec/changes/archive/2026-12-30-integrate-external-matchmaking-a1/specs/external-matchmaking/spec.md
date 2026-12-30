# Spec Delta

## MODIFIED Requirements

### Requirement: Matchmaking decisions can be delegated to an external service
The matchmaking system SHALL be able to delegate match resolution to an external service implementing the external matchmaking contract. For each delegated decision the system SHALL send the player's collected information to the external service and receive a proposed match update; the open match pool SHALL reach the external service through the pool synchronization stream, not carried on each submission. When no external service is configured, the system SHALL use its local match resolution strategy and SHALL NOT call the external service.

#### Scenario: External service configured
- **WHEN** an external service address is configured and the worker dequeues a player
- **THEN** the system SHALL submit the player's collected information to the external service and receive a proposed match update

#### Scenario: No external service configured
- **WHEN** no external service address is configured
- **THEN** the system SHALL resolve matches with the local strategy and SHALL NOT call the external service

### Requirement: Open match pool is versioned and propagated immediately on acceptance
The system SHALL push the open match pool to the external service over the pool synchronization stream, with a monotonically increasing version, and SHALL propagate an updated pool immediately after accepting a proposed match update, rather than on a periodic sweep.

#### Scenario: Pool update propagates on acceptance
- **WHEN** a proposed match update is accepted
- **THEN** the system SHALL push the updated pool to the external service over the synchronization stream immediately

#### Scenario: Pool version advances
- **WHEN** the pool has been pushed twice
- **THEN** the second push SHALL carry a version greater than the first

#### Scenario: Stream break heals with a resync
- **WHEN** the pool synchronization stream breaks and is re-established
- **THEN** the system SHALL re-push the current pool so the external service's view resumes from the latest version

## ADDED Requirements

### Requirement: The external contract exposes a single matchmaking service
The external matchmaking contract SHALL define exactly one service — `ExternalMatchmakingSyncedPoolService` — with a unary `SubmitPlayer` RPC for per-player resolution and a client-streaming `SyncPool` RPC for pool synchronization. The contract SHALL NOT define alternative service shapes.

#### Scenario: Contract surface
- **WHEN** reviewing the external matchmaking contract definitions
- **THEN** exactly one service SHALL be exposed, offering player submission and pool synchronization

#### Scenario: Per-player submission and streamed pool
- **WHEN** an external implementer builds against the contract
- **THEN** player information SHALL arrive through unary submissions and pool snapshots SHALL arrive through the client-streaming synchronization RPC

### Requirement: The contract is documented for independent implementation
The contract's documentation — API doc comments and an implementer guide — SHALL give an external implementer everything needed to build against the contract without reading Bricks source: message semantics, the synchronization stream lifecycle (open, apply, gap-resync, reconnect), the immediacy obligation, staleness and Bricks validation behavior, failure handling, and observability expectations.

#### Scenario: Implementer guide covers the lifecycle
- **WHEN** an implementer reads the contract documentation
- **THEN** the stream lifecycle, resync, and failure expectations SHALL be stated

#### Scenario: Validation behavior is documented
- **WHEN** reviewing the contract documentation
- **THEN** the documentation SHALL explain that Bricks validates every proposal against membership, capacity, and in-flight collision checks and rejects invalid proposals

#### Scenario: Observability expectations are documented
- **WHEN** reviewing the contract documentation
- **THEN** the documentation SHALL state the expectation that implementations propagate incoming trace context and emit their own decision spans and metrics