# Proposal

## Why

Matchmaking today supports exactly one match type: one global queue, one static
configuration, and retry counts hardcoded as constants. Different match types
need different team compositions, different external services, and different
retry/timeout behavior — and they need to be definable without redeploying the
system. Players must be able to say which match type they are joining.

## What Changes

- Matchmaking queues become plural: each match type is a **queue**, identified
  by a queue id, defined in dynamic data rather than deployment configuration.
- Queue configuration moves into **dynamic data** stored in the settings service
  (durable) and kept in memory by the matchmaking service and workers, updated
  live via change notification. Per-queue configuration includes: teams
  (label + size objects), external matchmaking and allocator service endpoints,
  player and match retry configuration, and the queue-varying knobs that sit in
  static config today (leaver timeout/patchiness, worker concurrency). Match
  size is now derived from the team composition; the retry counts that are
  constants in code become configurable knobs.
- A new **Watch RPC on the settings service** streams settings changes to
  watchers: full current state on connect, deltas on every change.
- `RequestMatch` requests gain a **queue identifier** and an **arbitrary
  external data blob**; the blob is forwarded to the external matchmaking and
  server allocator services.
- The matchmaking worker becomes a **supervisor** that reconciles one worker
  (and one allocation loop) per configured queue from the dynamic registry;
  queues appear and disappear purely through settings data.
- **Teams become real**: Bricks enforces per-team capacity, a match publishes
  when all its teams are full, and pool snapshots expose per-team occupancy.
  **BREAKING** (external matchmaking contract): `PlayerPlacement` carries a
  team **label** (string) in place of the team **index** (int) — the contract
  is days old with no deployed consumers, so the field is replaced in place.
- `MatchFound` surfaces each player's team label (additive: `Player.team_label`).
- External contracts carry the blob: `SubmitPlayerRequest` and
  `AllocateServerRequest` gain an external-data field (additive).
- Queue-scoped knobs are **removed from static config** (config surface change:
  environment overrides for them no longer apply; they live in settings data).
  Static config keeps only shared infrastructure: serving address, NATS/Valkey
  addresses, observability.

Out of scope:

- **Fleet-shared match pool** — the existing `SharedMatchPool` is in-process
  only; its fleet semantics ("fleet deployments share one pool across
  matchmaker instances") are incomplete and are tracked as a separate task.
  Horizontal scaling of per-queue workers is gated on that work; this change
  lands fleet-agnostic and is correct under a single supervisor instance per
  queue today.
- **Queue-ownership claims** — only needed if multiple supervisors run the same
  queue without the fleet-shared pool; not part of this change.
- Player-facing team information beyond `MatchFound`.
- External services learning team structure beyond pool occupancy.

## Capabilities

### New Capabilities

- `settings-change-notification`: the settings service notifies watchers of
  settings changes — a watch stream carrying full current state on connect and
  deltas on every change, self-healing across stream breaks.

### Modified Capabilities

- `matchmaking`: queues become plural and are defined in dynamic data;
  enrollment carries a queue identifier and external data blob; the worker
  runs as a per-queue supervisor reconciled from the registry; per-team capacity
  is enforced and matches publish when all teams are full; `MatchFound` carries
  team labels; queue, leaver, and retry semantics are scoped per queue.
- `external-matchmaking`: placements carry a team label in place of a team
  index; validation gains per-team capacity and label-validity checks; player
  submissions carry the external data blob; pool snapshots expose per-team
  occupancy.
- `server-allocator`: allocation requests carry the external data blob.

## Impact

- **API / proto**: `bricks/v1/matchmaking/request_match.proto`
  (`RequestMatchRequest`, `Player`), `bricks/external/v1/matchmaking/matchmaking.proto`
  (`PlayerPlacement`, `SubmitPlayerRequest`, `MatchInfo`),
  `bricks/external/v1/allocator/allocator.proto` (`AllocateServerRequest`),
  settings proto (new Watch RPC).
- **Services**: matchmaking (gRPC service, worker, allocator worker, core bus
  and queue model — per-queue subjects), settings (watch RPC + notifier),
  gateway (no new player-facing routes; settings writes are already exposed).
- **Libs**: settings client gains watch support; the static config loader is
  unchanged for the remaining infrastructure knobs.
- **Docs**: external matchmaking and server allocator implementer guides
  (contract changes), architecture doc.
- **Deployment**: matchmaking k8s config no longer carries queue knobs;
  settings data must be seeded with queue configuration, including a `default`
  queue so existing clients (which send no queue id) keep working during
  migration.