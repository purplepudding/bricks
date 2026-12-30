# Spec Delta

## Purpose

Defines the externally implemented matchmaking contract: the matchmaking system sends the player information it has collected and the current open match pool to an external service, which returns proposed match updates that the system validates against match configuration before accepting and placing matches.

## ADDED Requirements

### Requirement: Matchmaking decisions can be delegated to an external service
The matchmaking system SHALL be able to delegate match resolution to an external service implementing the external matchmaking contract, sending the player information it has collected and the current open match pool, and receiving proposed match updates. When no external service is configured, the system SHALL use its local match resolution strategy and SHALL NOT call the external service.

#### Scenario: External service configured
- **WHEN** an external service address is configured and the worker dequeues a player
- **THEN** the system SHALL send the player's collected information and the open match pool to the external service and receive a proposed match update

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
The system SHALL send the open match pool with a monotonically increasing version, and SHALL propagate an updated pool immediately after accepting a proposed match update, rather than on a periodic sweep.

#### Scenario: Pool update propagates on acceptance
- **WHEN** a proposed match update is accepted
- **THEN** the system SHALL propagate the updated pool to the external service immediately

#### Scenario: Pool version advances
- **WHEN** the pool has been propagated twice
- **THEN** the second propagation SHALL carry a version greater than the first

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