# Spec Delta

## MODIFIED Requirements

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

### Requirement: Matchmaking is exposed only through RequestMatch
The system SHALL expose matchmaking through the `RequestMatch` streaming RPC only; match resolution (existing match or new match) SHALL be internal to the system and SHALL NOT be exposed as a separate player-facing RPC. Server assignment SHALL be delegated to the external server allocation service when allocation is enabled and SHALL remain internal to the system when it is not.

#### Scenario: Client requests a match
- **WHEN** a player calls RequestMatch
- **THEN** the system SHALL enroll the player, the system SHALL resolve placement internally, and the result SHALL be delivered via the per-player subscription on the same streaming RPC

## ADDED Requirements

### Requirement: A dissolved match returns its players to matchmaking with a signal
When a match dissolves, the system SHALL return every seated player to the matchmaking queue with a fresh wait budget, and SHALL deliver a dissolution signal on each player's request stream so players are informed rather than stranded on a stream that never delivers a match result.

#### Scenario: Players are returned after dissolution
- **WHEN** a match dissolves
- **THEN** every seated player SHALL be re-enqueued for matchmaking with a fresh wait budget

#### Scenario: Players are informed of dissolution
- **WHEN** a match dissolves while a player's request stream is open
- **THEN** the player's streaming RPC SHALL receive a dissolution signal
