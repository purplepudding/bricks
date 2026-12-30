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
A separate worker process SHALL consume players from the queue, resolve the player's match (an existing suitable match or a new match), and place the player into the indicated match or create a new match. When a match reaches the configured size and server allocation is enabled, the worker SHALL enqueue the completed match for server allocation rather than publishing it directly; the match result SHALL be published only once the match carries an allocated server. When allocation is not enabled, the worker SHALL publish the completed match directly.

#### Scenario: Worker places player into existing match
- **WHEN** the worker dequeues a player and match resolution returns an existing match_id
- **THEN** the system SHALL transition the player to `matched` and add the player to that match

#### Scenario: Worker creates new match
- **WHEN** the worker dequeues a player and match resolution returns no suitable existing match
- **THEN** the system SHALL create a new match of the configured size and add the player

#### Scenario: Completed match publishes directly when allocation is disabled
- **WHEN** a match reaches the configured size and server allocation is not enabled
- **THEN** the system SHALL publish a match result

#### Scenario: Completed match awaits allocation when enabled
- **WHEN** a match reaches the configured size and server allocation is enabled
- **THEN** the system SHALL enqueue the match for server allocation and SHALL NOT publish a match result until a server is allocated

### Requirement: Match result is pushed to the player via per-player NATS subscription
The system SHALL publish a match result to a per-player NATS subject of the form `matchmaking.match.found.{playerID}` and the player's streaming RPC SHALL receive the result and close the stream. When the match carries an allocated server, the published result SHALL carry the match players together with the allocated server information.

#### Scenario: Player receives match result
- **WHEN** a match is created or assigned and the result is published to the player's per-player subject
- **THEN** the system SHALL deliver the `MatchFound` signal to the player's streaming RPC and close the stream

#### Scenario: Player receives match result with allocated server
- **WHEN** a match carrying an allocated server is published to the player's per-player subject
- **THEN** the `MatchFound` signal SHALL carry both the match players and the allocated server information

#### Scenario: Player receives leaver event
- **WHEN** a waiting player's gRPC stream closes or the leaver timeout expires
- **THEN** the system SHALL remove the player from the queue, clearing their waiting record

### Requirement: Leaver semantics keep players until disconnect or timeout
The system SHALL retain a player in the waiting state until their gRPC streaming connection closes, or until the configured leaver timeout elapses; it SHALL NOT remove a player solely for entering matchmaking.

#### Scenario: Player stays while waiting
- **WHEN** a player is enrolled and no match is found within the configured leaver timeout
- **THEN** the system SHALL remove the player from the waiting state due to leaver timeout, not due to entry

### Requirement: Matchmaking is exposed only through RequestMatch
The system SHALL expose matchmaking through the `RequestMatch` streaming RPC only; match resolution (existing match or new match) SHALL be internal to the system and SHALL NOT be exposed as a separate player-facing RPC. Server assignment SHALL be delegated to the external server allocation service when allocation is enabled and SHALL remain internal to the system when it is not.

#### Scenario: Client requests a match
- **WHEN** a player calls RequestMatch
- **THEN** the system SHALL enroll the player, the system SHALL resolve placement internally, and the result SHALL be delivered via the per-player subscription on the same streaming RPC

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

### Requirement: Match decisions are traced
The matchmaking worker SHALL trace match resolution: each decision SHALL produce a span recording the player being resolved and the outcome — an accepted proposal, a rejection reason, or a failure. When resolution is delegated to an external service, the trace SHALL record the data going out (the player information and the pool version sent) and coming back (the proposed update), and the call SHALL carry trace context so the external service's spans join the same trace.

#### Scenario: Decision produces a span
- **WHEN** the worker resolves a player, with the local strategy or an external service
- **THEN** a span SHALL record the player identity and the decision outcome

#### Scenario: External call records payload and joins the trace
- **WHEN** the worker submits a player to an external service
- **THEN** the trace SHALL record the player information sent and the proposed update received, and the call SHALL propagate trace context to the external service

#### Scenario: Sync stream pushes are recorded
- **WHEN** the worker pushes a pool snapshot over the synchronization stream
- **THEN** the stream's trace SHALL record the push, including its version

#### Scenario: Failed external call is recorded
- **WHEN** the external service call fails
- **THEN** the span SHALL record the error and the worker SHALL continue tracing its subsequent decisions

### Requirement: Matchmaking key metrics are exported
The matchmaking worker SHALL export metrics for the key matchmaking numbers: players matched (a counter from which the matched rate is derived), time to match (a histogram of enqueue-to-publish latency), guardrail rejections counted by reason, external-service call failures, pool version lag at decision time, and decision latency. Export SHALL follow the service's observability configuration.

#### Scenario: Matched players and time to match recorded
- **WHEN** a match is published
- **THEN** the matched counter SHALL increment and the time-to-match histogram SHALL record the player's enqueue-to-publish latency

#### Scenario: Rejections counted by reason
- **WHEN** a proposed update is rejected by the guardrail
- **THEN** the rejection counter SHALL increment with the rejection's reason

#### Scenario: Pool lag recorded at decision time
- **WHEN** a decision is issued while the external service's pool view trails the worker's current pool version
- **THEN** the pool version lag SHALL be recorded

#### Scenario: Observability disabled
- **WHEN** the worker runs with observability disabled
- **THEN** the system SHALL NOT export metrics or traces

### Requirement: A dissolved match returns its players to matchmaking with a signal
When a match dissolves, the system SHALL return every seated player to the matchmaking queue with a fresh wait budget, and SHALL deliver a dissolution signal on each player's request stream so players are informed rather than stranded on a stream that never delivers a match result.

#### Scenario: Players are returned after dissolution
- **WHEN** a match dissolves
- **THEN** every seated player SHALL be re-enqueued for matchmaking with a fresh wait budget

#### Scenario: Players are informed of dissolution
- **WHEN** a match dissolves while a player's request stream is open
- **THEN** the player's streaming RPC SHALL receive a dissolution signal
