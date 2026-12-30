# Spec Delta

## ADDED Requirements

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