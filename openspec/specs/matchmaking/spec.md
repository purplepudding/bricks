# matchmaking Specification

## Purpose
Lets players be collected onto a queue, consumed by a worker that places them into matches, and notified of their match result via a per-player subscription route.

## Requirements

### Requirement: Player enrollment extracts identity from JWT
The system SHALL extract the player identifier from the JWT presented on the gRPC request metadata and use it as the player identity, rather than generating an identifier client-side.

#### Scenario: Enrollment uses JWT player id
- **WHEN** a player calls RequestMatch with a valid JWT containing a player identifier
- **THEN** the system SHALL persist and enqueue the player using the JWT-derived identifier

### Requirement: Player enrollment enqueues onto the queue
The system SHALL enqueue the player onto the matchmaking queue; the queue record (identity, state `waiting`, enqueue time) is the player's persisted state, and no separate player record is written to the distributed store.

#### Scenario: Successful enrollment
- **WHEN** a player calls RequestMatch with a valid JWT
- **THEN** the system SHALL enqueue the player onto the queue and return an `AwaitingMatch` signal on the streaming RPC

#### Scenario: Enrollment fails for invalid player id
- **WHEN** a player calls RequestMatch with a JWT lacking a player identifier
- **THEN** the system SHALL return an INVALID_ARGUMENT error

### Requirement: Worker consumes from the queue and places players into matches
A separate worker process SHALL consume players from the queue, resolve the player's match (an existing suitable match or a new match), and place the player into the indicated match or create a new match.

#### Scenario: Worker places player into existing match
- **WHEN** the worker dequeues a player and match resolution returns an existing match_id
- **THEN** the system SHALL transition the player to `matched`, add the player to that match, and publish a match result

#### Scenario: Worker creates new match
- **WHEN** the worker dequeues a player and match resolution returns no suitable existing match
- **THEN** the system SHALL create a new match of the configured size, add the player, and publish a match result

### Requirement: Match result is pushed to the player via per-player NATS subscription
The system SHALL publish a match result to a per-player NATS subject of the form `matchmaking.match.found.{playerID}` and the player's streaming RPC SHALL receive the result and close the stream.

#### Scenario: Player receives match result
- **WHEN** a match is created or assigned and the result is published to the player's per-player subject
- **THEN** the system SHALL deliver the `MatchFound` signal to the player's streaming RPC and close the stream

#### Scenario: Player receives leaver event
- **WHEN** a waiting player's gRPC stream closes or the leaver timeout expires
- **THEN** the system SHALL remove the player from the queue, clearing their waiting record

### Requirement: Leaver semantics keep players until disconnect or timeout
The system SHALL retain a player in the waiting state until their gRPC streaming connection closes, or until the configured leaver timeout elapses; it SHALL NOT remove a player solely for entering matchmaking.

#### Scenario: Player stays while waiting
- **WHEN** a player is enrolled and no match is found within the configured leaver timeout
- **THEN** the system SHALL remove the player from the waiting state due to leaver timeout, not due to entry

### Requirement: Matchmaking is exposed only through RequestMatch
The system SHALL expose matchmaking through the `RequestMatch` streaming RPC only; match resolution (existing match or new match, including server assignment) SHALL be internal to the worker and SHALL NOT be exposed as a separate RPC.

#### Scenario: Client requests a match
- **WHEN** a player calls RequestMatch
- **THEN** the system SHALL enroll the player, the worker SHALL resolve placement internally, and the result SHALL be delivered via the per-player subscription on the same streaming RPC

### Requirement: Server is an extensible object and optional
The `Match` message SHALL contain an optional extensible `Server` object (currently a single `name` field, allowing further fields to be added later) that downstream services may populate; the system SHALL not require it.

#### Scenario: Match without server
- **WHEN** a match is created and no server is assigned
- **THEN** the system SHALL persist the match with no server object set

### Requirement: Bus is pluggable over NATS with a Valkey stub available
The system SHALL define a `MatchmakingBus` abstraction covering enqueue, dequeue, publish, and subscribe operations, with an initial `NATSBus` implementation and a `ValkeyBus` stub available for later benchmarking.

#### Scenario: NATS bus publishes and subscribes
- **WHEN** the NATSBus is used to publish a match and subscribe a player
- **THEN** the system SHALL deliver the published match to the subscriber on the per-player subject

#### Scenario: ValkeyBus stub exists
- **WHEN** the ValkeyBus stub is instantiated
- **THEN** the system SHALL provide enqueue, dequeue, publish, and subscribe methods that compile and are ready for benchmarking implementation
