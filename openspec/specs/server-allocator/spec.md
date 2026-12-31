# server-allocator Specification

## Purpose

Defines the externally implemented server allocation contract: once a match is full, Bricks queues it awaiting allocation, and an external service assigns a game server endpoint to the match, which Bricks attaches to the match and publishes to every seated player.

## Requirements

### Requirement: Server allocation is delegated to an external service
When server allocation is enabled for a queue, the system SHALL delegate the allocation of a game server for that queue's completed match to the allocator configured for that queue: the system SHALL send the match's information, including each seated player's external data, and SHALL receive the match back with its allocated server endpoint. When a queue has no allocator configured, the system SHALL publish completed matches without a server and SHALL NOT call the external allocator.

#### Scenario: Allocator configured
- **WHEN** a queue has an allocator address configured and a match of that queue reaches full team capacity
- **THEN** the system SHALL send the match's information to that queue's external allocator and receive the match with its allocated server endpoint

#### Scenario: No allocator configured
- **WHEN** a queue has no allocator address configured and a match reaches full team capacity
- **THEN** the system SHALL publish the match without a server and SHALL NOT call the external allocator

### Requirement: The allocation contract is a standalone unary service
The server allocation contract SHALL define exactly one service offering a unary `AllocateServer` RPC: the request SHALL carry the match's identity and seated players, each player carrying their external data, and the response SHALL carry the match with its allocated server endpoint. The contract SHALL be internal-network traffic between Bricks and the allocator, never player-facing.

#### Scenario: Contract surface
- **WHEN** an external implementer reviews the allocation contract definitions
- **THEN** exactly one unary service SHALL be exposed, taking match information and returning the match with an allocated server endpoint

#### Scenario: Contract is not player-facing
- **WHEN** reviewing the allocation contract
- **THEN** it SHALL carry no player-facing HTTP annotations and SHALL be reachable only on the internal network

#### Scenario: Seated players carry external data
- **WHEN** reviewing the allocation contract's request message
- **THEN** each seated player SHALL carry the external data provided at enrollment

### Requirement: Allocation is idempotent per match
The system SHALL use the match identity as the allocation key. Because delivery from the allocation queue is at least once, the contract SHALL require implementations to allocate at most one server per match identity: a repeated allocation request for the same match SHALL return the already-allocated server rather than allocate a second one.

#### Scenario: Duplicate allocation request
- **WHEN** the allocator receives a second allocation request for a match it has already allocated
- **THEN** the response SHALL carry the match's existing allocated server and no second server SHALL be allocated

### Requirement: Completed matches are queued awaiting allocation
When every team of a match is full and allocation is enabled, the system SHALL enqueue the match onto the allocation queue for that match's queue rather than publishing it directly. Each queue SHALL have its own allocation queue, and matches awaiting allocation SHALL survive a restart of the system that enqueued them.

#### Scenario: Full match is queued
- **WHEN** every team of a match is full with allocation enabled
- **THEN** the system SHALL enqueue the match awaiting allocation on its queue's allocation queue and SHALL NOT publish a match result

#### Scenario: Queue survives restart
- **WHEN** the system restarts with matches awaiting allocation in the queue
- **THEN** those matches SHALL still be queued for allocation after the restart

#### Scenario: Allocation queues are per queue
- **WHEN** matches from two different queues await allocation
- **THEN** a queue's allocator loop SHALL consume only matches from that queue's allocation queue

### Requirement: The allocator worker allocates and publishes
For each configured queue, a dedicated allocator loop SHALL consume matches from that queue's allocation queue, call that queue's external allocator for each match, attach the allocated server to the match, and publish the match result to every seated player. Allocation calls SHALL run in the allocator loop's own loop and SHALL NOT block match-decision processing.

#### Scenario: Allocation publishes the match
- **WHEN** the queue's allocator loop dequeues a match and the external allocator returns an allocated server
- **THEN** the system SHALL attach the server to the match and publish the match result to every seated player

#### Scenario: Allocation does not stall decisions
- **WHEN** an allocation call is slow or in flight
- **THEN** match-decision processing SHALL continue unaffected

### Requirement: Failed allocation retries are bounded and the match dissolves
The system SHALL retry a failed allocation a bounded number of times, per the match allocation retry configuration for the match's queue. When the retry cap is exhausted, the system SHALL dissolve the match — it SHALL NOT be published and SHALL NOT receive a server — releasing its seated players back to the matchmaking flow.

#### Scenario: Allocation fails and is retried
- **WHEN** the external allocator returns an error for a match and the retry cap configured for the match's queue is not exhausted
- **THEN** the system SHALL retry the allocation for that match

#### Scenario: Retry cap exhausted dissolves the match
- **WHEN** allocation for a match fails and the retry cap is exhausted
- **THEN** the system SHALL dissolve the match without publishing it and without allocating a server

### Requirement: The contract is documented for independent implementation
The allocation contract's documentation — API doc comments and an implementer guide — SHALL give an external implementer everything needed to build against the contract without reading Bricks source: request and response semantics including the external data carried on seated players, the idempotency obligation, failure handling, and observability expectations (trace-context propagation and span/metric expectations).

#### Scenario: Implementer guide covers the contract
- **WHEN** an implementer reads the allocation contract documentation
- **THEN** the request and response semantics, the external-data expectations, the idempotency obligation, and the failure-handling expectations SHALL be stated

#### Scenario: Observability expectations are documented
- **WHEN** reviewing the contract documentation
- **THEN** the documentation SHALL state the expectation that implementations propagate incoming trace context and emit their own allocation spans and metrics