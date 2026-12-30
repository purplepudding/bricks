# server-allocator Specification

## Purpose

Defines the externally implemented server allocation contract: once a match is full, Bricks queues it awaiting allocation, and an external service assigns a game server endpoint to the match, which Bricks attaches to the match and publishes to every seated player.

## Requirements

### Requirement: Server allocation is delegated to an external service
When server allocation is enabled, the system SHALL delegate the allocation of a game server for a completed match to an external service implementing the server allocation contract: the system SHALL send the match's information and SHALL receive the match back with its allocated server endpoint. When no allocator is configured, the system SHALL publish completed matches without a server and SHALL NOT call the external service.

#### Scenario: Allocator configured
- **WHEN** an allocator address is configured and a match reaches the configured size
- **THEN** the system SHALL send the match's information to the external allocator and receive the match with its allocated server endpoint

#### Scenario: No allocator configured
- **WHEN** no allocator address is configured and a match reaches the configured size
- **THEN** the system SHALL publish the match without a server and SHALL NOT call the external allocator

### Requirement: The allocation contract is a standalone unary service
The server allocation contract SHALL define exactly one service offering a unary `AllocateServer` RPC: the request SHALL carry the match's identity and seated players, and the response SHALL carry the match with its allocated server endpoint. The contract SHALL be internal-network traffic between Bricks and the allocator, never player-facing.

#### Scenario: Contract surface
- **WHEN** an external implementer reviews the allocation contract definitions
- **THEN** exactly one unary service SHALL be exposed, taking match information and returning the match with an allocated server endpoint

#### Scenario: Contract is not player-facing
- **WHEN** reviewing the allocation contract
- **THEN** it SHALL carry no player-facing HTTP annotations and SHALL be reachable only on the internal network

### Requirement: Allocation is idempotent per match
The system SHALL use the match identity as the allocation key. Because delivery from the allocation queue is at least once, the contract SHALL require implementations to allocate at most one server per match identity: a repeated allocation request for the same match SHALL return the already-allocated server rather than allocate a second one.

#### Scenario: Duplicate allocation request
- **WHEN** the allocator receives a second allocation request for a match it has already allocated
- **THEN** the response SHALL carry the match's existing allocated server and no second server SHALL be allocated

### Requirement: Completed matches are queued awaiting allocation
When a match reaches the configured match size and allocation is enabled, the system SHALL enqueue the match onto an allocation queue of matches awaiting allocation rather than publishing it directly. The queue SHALL be durable: matches awaiting allocation SHALL survive a restart of the system that enqueued them.

#### Scenario: Full match is queued
- **WHEN** a match reaches the configured size with allocation enabled
- **THEN** the system SHALL enqueue the match awaiting allocation and SHALL NOT publish a match result

#### Scenario: Queue survives restart
- **WHEN** the system restarts with matches awaiting allocation in the queue
- **THEN** those matches SHALL still be queued for allocation after the restart

### Requirement: The allocator worker allocates and publishes
A dedicated allocator worker SHALL consume matches from the allocation queue, call the external allocator for each match, attach the allocated server to the match, and publish the match result to every seated player. Allocation calls SHALL run in the allocator worker's own loop and SHALL NOT block match-decision processing.

#### Scenario: Allocation publishes the match
- **WHEN** the allocator worker dequeues a match and the external allocator returns an allocated server
- **THEN** the system SHALL attach the server to the match and publish the match result to every seated player

#### Scenario: Allocation does not stall decisions
- **WHEN** an allocation call is slow or in flight
- **THEN** match-decision processing SHALL continue unaffected

### Requirement: Failed allocation retries are bounded and the match dissolves
The system SHALL retry a failed allocation a bounded number of times. When the retry cap is exhausted, the system SHALL dissolve the match — it SHALL NOT be published and SHALL NOT receive a server — releasing its seated players back to the matchmaking flow.

#### Scenario: Allocation fails and is retried
- **WHEN** the external allocator returns an error for a match and the retry cap is not exhausted
- **THEN** the system SHALL retry the allocation for that match

#### Scenario: Retry cap exhausted dissolves the match
- **WHEN** allocation for a match fails and the retry cap is exhausted
- **THEN** the system SHALL dissolve the match without publishing it and without allocating a server

### Requirement: The contract is documented for independent implementation
The allocation contract's documentation — API doc comments and an implementer guide — SHALL give an external implementer everything needed to build against the contract without reading Bricks source: request and response semantics, the idempotency obligation, failure handling, and observability expectations (trace-context propagation and span/metric expectations).

#### Scenario: Implementer guide covers the contract
- **WHEN** an implementer reads the allocation contract documentation
- **THEN** the request and response semantics, the idempotency obligation, and the failure-handling expectations SHALL be stated

#### Scenario: Observability expectations are documented
- **WHEN** reviewing the contract documentation
- **THEN** the documentation SHALL state the expectation that implementations propagate incoming trace context and emit their own allocation spans and metrics