# Design

## Context

See proposal.md — Why. State of the world that shapes the approach:

- **One queue, static config.** `matchmaking-worker` is a single-process binary: one bus, one
  decider, one worker, one in-process `SharedMatchPool`. Queue knobs (`match_size`, `queue_size`,
  `worker_concurrency`, `leaver_timeout`, `leaver_patchiness`, `external_addr`, `allocator_addr`,
  `allocator_concurrency`) come from embedded YAML + one-shot settings + env. `queue_size` is a dead
  knob — declared in `WorkerConfig`, never read. Retry caps are code constants
  (`defaultMaxRetries = 3`, `defaultAllocationRetries = 3`).
- **Separate binaries.** `matchmaking-worker` (match decisions) and `allocator-worker`
  (allocation, exits when `allocator_addr` is empty) run as separate deployments. The allocation
  queue is a durable NATS pull consumer; `DequeuePlayer` on the players stream is a stub.
- **Bus subjects are global.** Players: `matchmaking.players`. Allocation:
  `matchmaking.allocation.queue`. Per-player results: `matchmaking.match.found.{playerID}` /
  `matchmaking.match.dissolved.{playerID}`.
- **Settings service is single-replica, Valkey-only.** Per-service hash store; `Set` is HMSET
  (merges keys, no delete primitive); struct values flatten to `:`-separated leaf keys, non-struct
  values (lists, scalars) store as one msgpack entry. No watch/notify today; the gateway already
  exposes `SetServiceSettings` as the admin write path. The matchmaking config pipeline already
  reads one-shot settings from it.
- **External contracts are ~1 day old** (`add-external-matchmaking-api`, `add-server-allocator`
  archives), so in-place field replacement is still viable. `AllocateServerRequest` reuses
  `PlayerInfo` from the external matchmaking contract.
- **`SharedMatchPool` is in-process only.** Its doc claims fleet sharing it does not deliver;
  true fleet semantics are incomplete work tracked separately (see Non-Goals).

## Goals / Non-Goals

**Goals:**

- Plural queues whose entire definition (teams, endpoints, retry/leaver/concurrency knobs) lives in
  dynamic settings data and updates live, without redeploy.
- Per-queue isolation of players, matches, pools, and allocation — enforced by subject scoping,
  not by convention.
- Real teams: per-team capacity enforced at the guardrail, matches publish when all teams are
  full, pool snapshots expose per-team occupancy.
- A fleet-agnostic landing: correct today under a single supervisor replica; horizontal scaling
  per queue is gated on the fleet-shared pool work, not redesigned here.
- A migration path where existing clients (no queue id) and external implementers (ignore
  additive fields) keep working unchanged.

**Non-Goals:**

- **Fleet-shared match pool** — incomplete today and tracked as a separate change. This design
  assumes one supervisor instance per fleet; per-queue horizontal scaling waits for that work.
  The pool task inherits these multi-queue requirements: pools keyed by queue id, fleet-accurate
  waiting view + player-in-at-most-one-match arbitration, per-queue sync-stream ownership or
  version gating, fleet-accurate retry accounting (retry count carried on the player record).
- **Queue-ownership claims** — only a bridge for multiple supervisors without the fleet pool;
  explicitly superseded by it.
- External services learning team structure beyond pool occupancy; player-facing team information
  beyond `MatchFound`.
- Global settings in watch payloads; queue-schema validation inside the settings service.

## Decisions

### D1: Queue registry lives in the settings service as a single `queues` list key

The `matchmaking` service's settings gain one key, `queues`, holding a list of queue objects:

```
queues = [
  { queue_id, teams: [{label, size}, ...],
    external_matchmaking_addr, allocator_addr,
    player_retry_cap, allocation_retry_cap,
    leaver_timeout, leaver_patchiness,
    worker_concurrency, allocator_concurrency }
]
```

Match size is not a knob — it derives from `sum(teams)`. The settings service stays schema-agnostic
(it stores opaque `structpb`); the queue object shape is owned by matchmaking.

*Why a single list key:* the store's `Set` merges keys and has no delete primitive, so per-queue
keys (`queues.default.*`) cannot express queue retirement. A list value is stored as one msgpack
hash entry, so one `Set` atomically replaces the whole registry — add, edit, and retire are all
one write, and partial-registry states cannot exist.

*Alternatives:* persistence service (NATS KV, typed `Key` oneof, Watch already exists) — rejected:
the user chose settings as the config home, it is already the service-config store, and the
matchmaking config pipeline reads from it. Per-queue hash keys — rejected: no delete, partial
updates, more reconciliation states.

### D2: Change notification is a `WatchServiceSettings` stream; every event carries the full per-service map

New RPC on `ServiceSettingsService`:

```
rpc WatchServiceSettings(WatchServiceSettingsRequest) returns (stream WatchServiceSettingsResponse)
// Request{service}, Response{settings map<string, structpb.Value>}
```

Every event carries the service's full current settings map: the first event on connect is the
full current state, each subsequent `Set` produces one event, and a reconnect produces a fresh
full state. No sequence numbers, no gap detection, no resume token.

*Why full-map events:* this mirrors the `SyncPool` self-healing shape the codebase already relies
on ("after a stream break the client reconnects and re-pushes the current pool"). It makes
"changes during a break" trivially correct — a reconnecting watcher cannot miss anything — and
removes diff/resume bookkeeping entirely. Settings maps are small; per-event bandwidth is
immaterial.

*Alternatives:* delta events with key-level diffs — rejected: requires change-detection and
resume machinery for no meaningful gain. Polling `GetServiceSettings` on a ticker — rejected:
adds latency and load with no change signal. NATS push from settings — see D3.

### D3: Notifier behind an internal seam, in-process fan-out for now

`SetForService` publishes to a notifier after `store.Set` succeeds. The notifier interface lives
in settings core; the initial implementation fans out to active watch streams in-process. The
seam exists so the transport can move to NATS when settings scales out (multi-replica) without
touching the RPC surface or the watchers.

*Why not NATS now:* settings is single-replica and Valkey-only today; adding a NATS dependency
buys nothing and creates an operational surface. The single-replica fan-out is correct as long
as settings has one replica — the same assumption the service already ships under.

### D4: Watch payloads carry the raw per-service store view, not the globals-merged view

`GetForService` merges global and per-service settings for reads; watch events carry the
per-service store view as stored. The notifier hook therefore stays at exactly one place
(`SetForService`/store level) and the stream is not coupled to global-merge logic or to global
change notification. Watchers apply the same key expansion they use for reads.

*Trade-off:* global-only changes are not notified until a watcher reconnects. Globals are
platform defaults that rarely change and are out of scope for this change; acceptable.

### D5: `matchmaking-worker` becomes a supervisor; `allocator-worker` is retired

The supervisor process:

1. Connects the settings watch (plus an initial `Get` at boot for the starting registry).
2. Validates each registry update; applies last-good on invalid (D6).
3. Reconciles: for each configured queue, ensures exactly one match worker and one allocator
   loop are running; stops workers for retired queues.

Static config keeps only infrastructure: serving address, NATS/Valkey addresses, observability,
and the settings address. Everything queue-shaped leaves the `Config` struct (D12).

The standalone `allocator-worker` binary and deployment are retired: its function folds into the
per-queue allocator loop, so queue lifecycle lives in one place instead of two binaries
reconciling the same registry. Allocation remains safe under multiple supervisor replicas — the
allocation queue is a durable pull consumer and the allocator contract is idempotent per match —
but match-side state (seated, open matches, pool versions) is per-process, so the multi-queue
landing assumes a single supervisor replica until the fleet-shared pool work lands.

*Alternatives:* keep `allocator-worker` watching the registry too — rejected: duplicates
lifecycle logic across two binaries. Queue-ownership claims so several supervisors could split
queues today — explicitly out of scope (superseded by the fleet-pool task; see Non-Goals).

### D6: Consumer-side validation with last-good application; queue retirement drains

The settings service stores opaque values, so the queue schema is validated by matchmaking when
a registry update is applied. An invalid update is rejected in favor of the last-good registry,
with an error log and a metric — a bad admin write cannot take matchmaking down.

Queue retirement sequence (queue removed from the registry):

1. Enrollment for the queue id is rejected (`INVALID_ARGUMENT`) at the gRPC service.
2. Players still waiting on it receive a `MatchDissolved` signal on their request stream and are
   removed from the queue — informed, not stranded on a stream that will never deliver.
3. The queue's worker stops: in-flight decisions finish, no new dequeues. The allocator loop for
   the queue drains its allocation queue the same way (allocation is per match, not per queue, so
   matches already queued still allocate and publish).
4. Matches that exist at retirement continue through completion/allocation/publish independently
   of the queue — a match is an object, not a queue member.

### D7: Per-queue bus scoping by subject

- Players: `matchmaking.players.{queue_id}` stream per queue (replaces the global
  `matchmaking.players`).
- Allocation: `matchmaking.allocation.{queue_id}` with a per-queue durable consumer name
  (replaces `matchmaking.allocation.queue` + the shared `allocator` consumer).
- Per-player result subjects (`matchmaking.match.found.{playerID}`,
  `matchmaking.match.dissolved.{playerID}`) are unchanged — player identity is queue-agnostic.

Subject scoping makes cross-queue consumption impossible by construction rather than by
discipline. Queue count bounds the stream/consumer count; names are deterministic
(`allocator-{queue_id}`).

Leaver cleanup moves from the matchmaking service (one global goroutine, static timeout) into
each queue's worker (queue-scoped timeout/patchiness, queue-scoped listing); the service-level
cleanup goroutine is removed.

### D8: Teams are labels with sizes, enforced at the guardrail

Queue teams are a list of `{label, size}` — any number of teams, any sizes, arbitrary labels.
The match model holds seats per team label (replacing `Match.Parties [][]Player` indexed by
position). The guardrail enforces, per proposal:

- the placement's team label is configured for the player's queue;
- the team would not exceed its size;
- party count does not exceed `sum(sizes)` (existing capacity check, re-derived).

A match publishes when every team is full. The internal player record carries a `TeamLabel` set
at seating — it feeds the guardrail and the `MatchFound` construction.

*Alternative:* keep `team_index` and map labels to indices — rejected: the label is the external
identity; an index mapping is state with no benefit.

### D9: Wire changes

Player-facing (`bricks/v1/matchmaking/request_match.proto`):

- `RequestMatchRequest`: `queue_id` (field 2, string), `external_data` (field 3, bytes).
  `port` (field 1) stays unused as today.
- `Player`: `team_label` (field 3, string) — additive; rides on `MatchFound.players`.
- `AwaitingMatch`, `MatchDissolved` unchanged.

External matchmaking (`api/proto/bricks/external/v1/matchmaking/matchmaking.proto`):

- `PlayerInfo.external_data` (field 6, bytes) — additive. Because `AllocateServerRequest` reuses
  `PlayerInfo`, this one field carries the blob to **both** external contracts; no allocator
  proto field is needed.
- `PlayerPlacement` field 2: `team_index` (int32) → `team_label` (string) — **in-place
  replacement, BREAKING**. The contract is ~1 day old with no deployed consumers; verify before
  merge (fallback: deprecate-and-add if any consumer exists).
- `MatchInfo.teams` (field 4): `repeated TeamOccupancy { label, size, seated }` — additive;
  pool snapshots expose per-team occupancy.

Settings (`api/proto/bricks/v1/settings/service.proto`): `WatchServiceSettings` + the two
messages from D2.

*Why `bytes` for the blob:* opaque to Bricks, arbitrary structure, length-capped with zero schema
coupling, cheap validation. *Alternative:* `Struct`/JSON — rejected: couples Bricks to a shape it
never interprets and moves validation burden into the store. Cap: 64 KiB at enrollment,
`INVALID_ARGUMENT` above.

### D10: Default-queue fallback and seeding parity

An empty `queue_id` enrolls on the `default` queue; a non-empty id absent from the registry is
rejected. Deployment seeds settings with a `default` queue whose config mirrors today's static
behavior: teams matching the current `match_size` shape, leaver 30s/5s, current concurrency,
current external/allocator addresses, retry caps equal to today's constants (3/3). Existing
clients and existing external behavior are unchanged until someone opts into a queue — the
behavior change is opt-in, not switch-flip.

### D11: Retry configuration

Player retry cap and match allocation retry cap become per-queue knobs; defaults match today's
code constants so seeded behavior is identical. Allocation backoff stays a code constant
(100 ms): the queue schema carries retry caps only, and backoff can be promoted to a knob later
if a queue ever needs it.

### D12: Static config cleanup

Removed from `matchmaking/config` + `defaults.yaml`: `match_size` (derives from teams),
`queue_size` (dead knob — removed, not migrated), `worker_concurrency`, `leaver_timeout`,
`leaver_patchiness`, `external_addr`, `allocator_addr`, `allocator_concurrency`. Kept:
`config.Microservice` fields (serving), `valkey`, `nats`, observability, settings address.
Env overrides for the removed knobs stop applying — documented as a config-surface break in the
proposal.

## Risks / Trade-offs

- **[Settings unreachable at boot]** → The supervisor retries watch + initial fetch with backoff
  and runs zero queues (loud failure, no silent fallback queue — a wrong default queue would
  misroute players). Seeding settings before deploy is a deployment prerequisite.
- **[Watch stream break]** → Self-healing full re-push (D2) plus reconnect backoff; last-good
  registry keeps running meanwhile.
- **[Invalid queue config written via the admin path]** → Consumer-side validation with
  last-good application, error log, and metric (D6). Settings stays schema-agnostic; the failure
  mode is "matchmaking keeps running with the old registry", not outage.
- **[In-place `team_index` → `team_label` replacement breaks a deployed external consumer]** →
  Verify no consumers exist before merge (contract is ~1 day old); if one does, fall back to
  deprecate-and-add for that field only.
- **[Rollback strands players]** → Old binaries read `matchmaking.players`, new writes go to
  `matchmaking.players.{queue_id}`. Rollback is a full-stack redeploy with the previous image;
  players enqueued on new subjects mid-flight are stranded until drained. Accepted: migrations
  of this size ship forward.
- **[Duplicate supervisor replicas during rollout]** → Match-side state diverges and players can
  double-seat. Mitigation: keep one supervisor replica until the fleet-shared pool lands; this is
  the same exposure today's single-process worker already has.
- **[Stream/consumer proliferation]** → Bounded by queue count; per-queue durable consumers are
  deterministic and cheap at expected queue counts.

## Migration Plan

1. **Settings watch lands first** (additive RPC + notifier; fully backward compatible — nothing
   breaks if matchmaking deploys later).
2. **Seed settings** with the `default` queue config at today's behavior (D10 parity).
3. **Deploy matchmaking**: supervisor + per-queue bus + proto additions + team enforcement;
   remove the `allocator-worker` deployment.
4. **Compatibility surface**: old players (no `queue_id`) fall back to `default`; external
   services ignore `PlayerInfo.external_data` and `MatchInfo.teams` until they adopt them; the
   only hard break is `PlayerPlacement.team_index` → `team_label`, gated on the no-consumer
   check.
5. **Rollback**: redeploy previous images. The `queues` settings key is ignored by old code;
   stranded-player caveat above applies.

## Open Questions

- Exact field naming inside the queue object (`external_matchmaking_addr` vs
  `external_addr`, etc.) — settled during prototyping; does not change the approach.