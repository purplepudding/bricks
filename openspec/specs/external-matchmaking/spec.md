# external-matchmaking Specification

## Purpose

Defines the externally implemented matchmaking contract: the matchmaking system sends the player information it has collected and the current open match pool to an external service, which returns proposed match updates that the system validates against match configuration before accepting and placing matches.

## Requirements

### Requirement: Matchmaking decisions can be delegated to an external service
The matchmaking system SHALL be able to delegate match resolution to an external service implementing the external matchmaking contract. For each delegated decision the system SHALL send the player's collected information to the external service and receive a proposed match update; the open match pool SHALL reach the external service through the pool synchronization stream, not carried on each submission. When no external service is configured, the system SHALL use its local match resolution strategy and SHALL NOT call the external service.

#### Scenario: External service configured
- **WHEN** an external service address is configured and the worker dequeues a player
- **THEN** the system SHALL submit the player's collected information to the external service and receive a proposed match update

#### Scenario: No external service configured
- **WHEN** no external service address is configured
- **THEN** the system SHALL resolve matches with the local strategy and SHALL NOT call the external service

### Requirement: Player information sent to the external service is complete
The player information sent to the external service SHALL carry the player's identity, address, latency, region, and enqueue time, and SHALL be treated as read-only input by the external service.

#### Scenario: Player information payload
- **WHEN** the worker sends player information for a dequeued player
- **THEN** the payload SHALL include identity, address, latency, region, and enqueue time

### Requirement: Proposed updates are validated against match configuration before acceptance
The system SHALL validate every proposed match update before accepting it: all referenced players are currently waiting; the resulting party count does not exceed the configured match size; and no player appears in more than one in-flight or pending proposal. A rejected proposal SHALL re-enqueue the player preserving its wait time, subject to a retry cap; a player exceeding the retry cap SHALL be dropped as timed out.

#### Scenario: Capacity exceeded
- **WHEN** a proposed match update would place a player into a match whose party count exceeds the configured match size
- **THEN** the system SHALL reject the proposal and re-enqueue the player preserving wait time

#### Scenario: Player no longer waiting
- **WHEN** a proposed match update references a player that is no longer waiting
- **THEN** the system SHALL reject the proposal

#### Scenario: In-flight collision
- **WHEN** a proposed match update places a player that already appears in an in-flight or pending proposal
- **THEN** the system SHALL reject the proposal

#### Scenario: Retry cap exceeded
- **WHEN** a player's re-enqueued proposal is rejected again after the retry cap has been exhausted
- **THEN** the system SHALL drop the player as timed out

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

### Requirement: Proposed match updates carry delta placements without server data
A proposed match update SHALL carry a match identifier and the player placements that decision seats — a player id and a team index — rather than a full match roster. Team index SHALL be 0 until a team or server allocator exists, and proposals SHALL NOT carry server information.

#### Scenario: Placement is merged on acceptance
- **WHEN** a proposed match update seating a player is accepted
- **THEN** the system SHALL merge that player's placement into the indicated match

#### Scenario: Team index
- **WHEN** the external service proposes a placement
- **THEN** the placement SHALL carry team index 0

### Requirement: External implementations return proposals immediately once decided
The external matchmaking contract SHALL require implementations to return a proposed match update immediately upon making a decision, without batching, waiting for pool synchronization, or performing additional work. The contract's API documentation SHALL state this obligation.

#### Scenario: Contract documentation states immediacy
- **WHEN** reviewing the external matchmaking API documentation
- **THEN** the requirement to respond immediately upon decision SHALL be stated

### Requirement: External service failure does not stop the worker
When a call to the external service fails, the system SHALL log the failure with context, SHALL NOT publish a match for the failed player, and SHALL continue processing subsequent players.

#### Scenario: External call fails
- **WHEN** the external service returns an error for a player
- **THEN** the system SHALL log the error and continue the worker loop without publishing a match for that player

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
