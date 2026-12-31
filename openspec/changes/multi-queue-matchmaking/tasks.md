# Tasks

## 1. Settings change notification

- [x] 1.1 Add `WatchServiceSettings` RPC and request/response messages to the settings proto and regenerate; verify with `mage gen` and `go build ./settings/...`
- [x] 1.2 Add the notifier seam in settings core and in-process fan-out: `SetForService` publishes after the store write; watch streams send full state on connect, the full per-service map after every change, and a fresh full state on reconnect; verify with unit tests for fan-out and an integration test covering connect, change delivery, and changes-during-break surviving a reconnect
- [x] 1.3 Add watch support to the settings client (`lib/clients/settingscli`); verify with an integration test against a running settings service: full state on connect, update on `Set`, self-healing full state on reconnect

## 2. Queue registry

- [x] 2.1 Implement the typed queue registry model and validation — `queue_id`, teams (`label`/`size`), external matchmaking and allocator addresses, player and allocation retry caps, leaver timeout/patchiness, worker/allocator concurrency — with last-good application on invalid updates; verify with unit tests: a valid registry parses, and invalid ones (duplicate/empty team labels, non-positive sizes, missing `queue_id`) are rejected while the last-good registry is retained
- [x] 2.2 Wire the registry source: initial `Get` at boot plus watch application with backoff retry when settings is unreachable; verify with unit tests against a fake settings client: initial load, update application, and retry on transient failure

## 3. Queue-scoped bus and player record

- [x] 3.1 Scope the bus per queue: player streams `matchmaking.players.{queue_id}`, allocation subjects `matchmaking.allocation.{queue_id}` with per-queue durable consumer names; update the `MatchmakingBus` interface, `NATSBus`, and the `ValkeyBus` stub; verify with unit tests: players on queue A are not returned by queue B's dequeue, allocation matches flow only on their queue's subject, and the existing per-player match-found/dissolved subject tests still pass
- [x] 3.2 Carry `queue_id`, `external_data`, and `TeamLabel` on the player queue record (label set at seating); dissolution re-enqueue preserves queue and blob; verify with unit tests: record shape and dissolution re-enqueue behavior

## 4. Contract changes

- [x] 4.1 Add `queue_id` and `external_data` to `RequestMatchRequest` and `team_label` to `Player` in the player-facing matchmaking proto; regenerate; verify with `mage gen`, `go build ./...`, and gateway compilation (changes are additive)
- [x] 4.2 Update the external matchmaking contract: `PlayerInfo.external_data` (additive), `PlayerPlacement` field 2 `team_index` → `team_label` (in-place replacement), `MatchInfo.teams` with `TeamOccupancy`; confirm before the replacement that no deployed external consumers exist (contract is ~1 day old), then regenerate; verify with `go build ./...`
- [ ] 4.3 Update allocator proto doc comments for external-data passthrough (no field changes — the blob rides `PlayerInfo` on seated players); regenerate; verify with `go build ./...` and the updated proto doc comments
- [ ] 4.4 Update the implementer guides `docs/external-matchmaking.md` (team-labelled placements, team-aware validation including label validity and per-team capacity, external data as read-only input, per-team pool occupancy) and `docs/external-server-allocation.md` (external data on seated players); verify by reviewing both guides against the regenerated contracts

## 5. Enrollment path

- [ ] 5.1 Update the `RequestMatch` handler: validate the queue id against the live registry (empty → `default` queue, unknown → `INVALID_ARGUMENT`), enforce the 64 KiB external-data cap (`INVALID_ARGUMENT`), and enqueue with queue scoping and blob; verify with unit tests for the validation matrix and an integration test enrolling on a named queue with the record landing on that queue's subject

## 6. Worker: teams, queue knobs, blob, metrics

- [ ] 6.1 Build worker configuration from the registry — retry caps, leaver timeout/patchiness, concurrency — replacing the static config knobs and code constants; move leaver cleanup into the per-queue worker and remove the service-level cleanup goroutine; verify with unit tests: the worker applies its queue's knobs and the leaver sweep uses the queue's timeout
- [ ] 6.2 Enforce teams at the guardrail: placement label must be configured for the queue, no team exceeds its size, party count ≤ `sum(teams)`; match seats keyed by team label; a match is complete when every team is full; verify with unit tests for each rejection reason and a publish-when-all-teams-full scenario
- [ ] 6.3 Extend the decider: `SubmitPlayer` carries `PlayerInfo.external_data`; `SyncPool` runs against the queue's own endpoint with per-team occupancy in snapshots; verify with unit tests against a fake external service: blob arrives, occupancy is present, and streams are per queue
- [ ] 6.4 Rework the allocator worker into a per-queue allocation loop: consume `matchmaking.allocation.{queue_id}`, call that queue's allocator with seated players carrying their external data, apply the queue's allocation retry cap, dissolve on cap exhaustion; verify with unit tests: blob on the allocation request, cap from config, dissolution on exhaustion
- [ ] 6.5 Carry team labels on `MatchFound` player entries and attribute metrics to the queue; verify with unit tests: `MatchFound` construction includes labels and metric emission carries the queue identifier

## 7. Supervisor and retirement

- [ ] 7.1 Implement the supervisor: reconcile one worker and one allocation loop per registry queue (start added, stop removed); rewire `matchmaking-worker`'s main as the supervisor entrypoint (settings watch wiring, observability, bus); verify with an integration test: adding a queue to the registry starts a consumer for it, removing it stops that consumer
- [ ] 7.2 Implement queue retirement: reject enrollment for the removed queue, deliver `MatchDissolved` to waiting players and remove them, drain the worker and allocation loop, while matches in progress continue to completion and publish; verify with an integration test: retiring a queue mid-wait signals waiters, rejects new enrollment, and an in-progress match still publishes
- [ ] 7.3 Retire the `allocator-worker` binary and its k8s deployment; verify with `mage dev matchmaking`: the supervisor runs against seeded settings and allocation flows through the per-queue loop with no allocator-worker deployment present

## 8. Config cleanup and seeding

- [ ] 8.1 Remove the queue knobs from `matchmaking/config` and `defaults.yaml` (`match_size`, `queue_size`, `worker_concurrency`, `leaver_timeout`, `leaver_patchiness`, `external_addr`, `allocator_addr`, `allocator_concurrency`), keeping infrastructure knobs, and update the config-surface documentation; verify with `go build ./...`, `go fmt ./...`, and the config loading tests
- [ ] 8.2 Seed the `default` queue configuration into settings for deployment, matching today's behavior (retry caps 3/3, leaver 30s/5s, teams mirroring the current match size); verify with a fresh dev deploy: a client sending no queue id enrolls on the `default` queue and matches exactly as before

## 9. Integration and close-out

- [ ] 9.1 End-to-end two-queue verification: queues with different team configs, players enrolled on both, matches publish with team labels, external data reaches mock external services and the allocator, and a queue retired mid-wait signals its waiters; verify with `mage integrationTest matchmaking` green
- [ ] 9.2 Full-suite verification: `go fmt ./...`, `mage test`, `mage integrationTest settings`; verify all green
- [ ] 9.3 Spec validity: `openspec validate multi-queue-matchmaking --strict`; verify valid

## Workflow follow-up

- The fleet-shared match pool is incomplete and tracked as a separate change (user-owned task): pools keyed by queue id, fleet-accurate waiting view plus player-in-at-most-one-match arbitration, per-queue sync-stream ownership or version gating, and fleet-accurate retry accounting carried on the player record (see design.md Non-Goals). Per-queue horizontal scaling is gated on it; this change lands fleet-agnostic under a single supervisor replica.
- Archive the change once implementation and review are complete (`openspec archive` / the opsx archive workflow).
- Verify the archived result: spec deltas landed in `openspec/specs/` for `matchmaking`, `external-matchmaking`, `server-allocator`, and the new `settings-change-notification`.