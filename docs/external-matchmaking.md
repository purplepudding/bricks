# External Matchmaking — Implementer Guide

This guide is everything an external service implementer needs to build against
Bricks' external matchmaking contract **without reading Bricks source**. The
contract surface itself lives in
[`api/proto/bricks/external/v1/matchmaking/matchmaking.proto`](../api/proto/bricks/external/v1/matchmaking/matchmaking.proto)
(package `bricks.external.v1.matchmaking`); this guide covers the semantics
around it: the synchronization-stream lifecycle, validation behavior, failure
handling, and observability expectations.

## Contract overview

Bricks' matchmaking worker delegates match resolution to an external service
implementing **one** gRPC service — `ExternalMatchmakingSyncedPoolService` —
with two RPCs:

| RPC | Shape | Purpose |
|-----|-------|---------|
| `SubmitPlayer` | unary | One player's information goes out; one proposed match update comes back. |
| `SyncPool` | client-streaming | Bricks pushes open-match-pool snapshots to the service as its view advances. |

The design in one sentence: **players arrive one at a time over unary calls;
the shared match pool is kept fresh for the service by a one-way stream of
pool snapshots** — the service decides each player against the pool it last
saw. The pool is *not* carried on each submission.

Enabling the contract is a deployment concern: a queue turns it on by
setting `external_matchmaking_addr` (an internal gRPC address) in its
registry configuration, and that queue's worker calls the external service;
with the field empty the queue runs its own local strategy. The contract
is internal-network traffic only — never player-facing — so it carries no HTTP
annotations.

A reference implementation lives in the Bricks tree at
`matchmaking/internal/external/` (a shared `PoolMatchmaker` decision core plus
the synced-pool server and a pool tracker that applies snapshots by version).
It is the canonical example of the obligations below; it is not required
reading, but it is a working target.

## Message semantics

All messages are defined in the proto file. The fields an implementer works
with:

- **`PlayerInfo`** — read-only input about one player: `id`, `address`,
  `latency_ms`, `region`, `queued_at_unix_ms`, and `external_data` — the
  opaque enrollment blob the player provided at enrollment (capped at
  64 KiB). Bricks never interprets the blob; it is read-only passthrough
  for whatever your service's enrollment flow designed it to carry. Never
  expect to modify Bricks state through these fields.
- **`MatchInfo`** — an open match Bricks holds: `match_id`, the seated
  `players`, `party_count`, and `teams` — one `TeamOccupancy` per team the
  match seats, each carrying the team's `label`, its configured `size`, and
  how many players are `seated` on it. The occupancy is what tells you which
  teams a match has and which still have room; `party_count` is the
  match-wide figure.
- **`MatchPool`** — a *full* snapshot of the open pool with a `version` that
  increases monotonically with every propagation. Because each snapshot is
  complete, applying the newest snapshot heals any gap left by missed updates.
  Note that completed matches may remain visible in snapshots: a full match
  (every team seated to its size) simply has no room.
- **`PlayerPlacement`** — seats one player (`player_id`) on a team:
  `team_label` names the team the player is placed on, and must be one of
  the teams configured for the player's queue (see `MatchInfo.teams` for
  the queue's teams and their occupancy). Bricks rejects placements naming
  an unconfigured label or seating beyond a team's size. Server placement
  for completed matches is a separate contract — see the
  [external server allocation guide](external-server-allocation.md).
- **`ProposedMatchUpdate`** — a proposed placement decision: a `match_id` plus
  the `placements` this decision seats. Placements are a **delta**, not a full
  roster — Bricks merges them into the match on acceptance. An **empty
  `match_id` asks Bricks to seat the placements as a new match**; a non-empty
  id references an open match from the pool view to fill.

A queue's match size is not a knob — it is derived from the queue's team
configuration: the sum of the team sizes. The reference server receives the
total at construction; your implementation reads per-team sizes and
occupancy from `MatchInfo.teams` to decide whether a match, or a team
within it, has room.

## `SubmitPlayer` semantics

One unary call per player decision. The obligations:

- **Immediacy obligation**: return the proposed update **the instant the
  decision is made** — without batching, without waiting for pool
  synchronization, and without performing additional work. The worker issues
  decisions concurrently (the dispatcher runs up to its configured
  concurrency), so a slow `SubmitPlayer` directly limits match throughput:
  throughput is bounded by in-flight decisions ÷ mean service time. Bricks
  imposes **no per-call deadline** — design your response budget accordingly.
- **One proposal per player**: the response carries the proposal for *this*
  player. A player receives exactly one match result: Bricks publishes the
  match when it becomes complete — every team seated to its size (or
  immediately, for the empty-match-id per-player shape).
- **Read-only input**: the player fields are input only — including the
  opaque `external_data` blob — decide from them plus your pool view.
- **"No decision yet"**: returning an empty proposal (no placements) is
  Bricks' "this player could not be seated yet" signal — the player is
  re-enqueued for another attempt (up to the retry cap; see *Validation and
  rejection*). Use it sparingly: every empty proposal costs the player a
  retry round-trip. A gRPC error is the other "I could not decide" outcome
  (see *Failure handling*).

## `SyncPool` lifecycle

The pool reaches your service exclusively through this client-streaming RPC.
The lifecycle, end to end:

1. **Open** — Bricks opens the stream when the worker starts, before any
   submission, and fails worker startup if the stream cannot be opened. The
   stream is long-lived (the process's lifetime); your server should handle
   stream termination (`EOF`/cancellation) as normal stream end.
2. **Apply** — snapshots arrive **immediately on acceptance**: every time the
   worker's pool view advances (a proposal is accepted), the next decision
   pushes the updated pool. There is **no periodic sweep**. Each snapshot
   carries a monotonically increasing `version`; apply it when it is newer
   than what you hold, ignore older or equal snapshots. You do not need to
   track per-message acks — `SyncPoolResponse` is intentionally empty.
3. **Gap detection** — a version jump (a snapshot newer than version + 1, or
   a reconnect) means updates were missed. Because every snapshot is a full
   pool, **applying the newest snapshot is the resync**: there is nothing to
   replay, and no state to reconcile beyond replacing your view.
4. **Reconnect + resync** — if the stream breaks (your service crashes or
   restarts, a network fault), Bricks' client heals automatically: it
   reconnects with backoff (starting at 100 ms, doubling up to 2 s) and
   **re-pushes the current pool exactly once** on the new stream. After your
   service restarts, that resync restores your view to the latest version —
   start empty, apply the resync, and decide.

While a stream is broken, Bricks keeps submitting players against whatever
view you still hold; its validation layer catches anything your stale view
proposes (see below). A broken stream never blocks a decision.

Two implementation notes:

- Bricks sends stream messages from a single serialized client path — expect
  snapshots in version order on the stream, one at a time.
- The resync may carry a version you have already seen (a resync of the
  current state); that is normal and idempotent — applying by version handles
  it.

## Staleness and Bricks validation

Your pool view **may be stale by the time you decide**: snapshots are pushed
as Bricks' view advances, but acceptances happen continuously, and your
service's processing adds lag. Stale views are expected, not a contract
violation — Bricks validates **every** proposed update against its own match
configuration before accepting it:

| Check | Rejection reason | Meaning |
|-------|------------------|---------|
| The proposal must seat the player it was made for | `not_seated` | Otherwise the player would be lost (dequeued, never matched, never re-enqueued). |
| Every referenced player must still be waiting | `membership` | A referenced player was seated by another accepted proposal or left the queue since your snapshot. |
| The merged party must not exceed the match size | `capacity` | The match size is the sum of the queue's team sizes; your view said the match had room, Bricks' authoritative state says it is full (another claimant won the seat first). |
| The placement's team label must be configured for the player's queue | `team_label` | The proposal seats the player on a team the queue does not define (typo, stale view, or a proposal meant for another queue). |
| No team may exceed its configured size | `team_capacity` | Your view said the team had room; Bricks' authoritative state says the team is full (another claimant won the seat first). |
| No referenced player may be claimed by another in-flight decision | `collision` | Two concurrent decisions both saw a pool without each other's pending match; the check prevents double-use. |

**What rejection means for the player**: a rejected proposal does not fail the
submission (the response was already returned) — Bricks re-enqueues the player
preserving its original wait time and submits it again, up to the retry cap
configured for the queue (default 3), after which the player is dropped as
timed out. In fleet deployments (several Bricks workers sharing one
authoritative pool), seat races between instances surface as `capacity` or
`team_capacity` rejections; the losing player simply retries, and match ids
are unique across instances so proposals never conflict on identifiers.

Validation is the safety net for stale or misbehaving views, not a substitute
for deciding well: rejections cost players retry rounds and tail latency.

## Failure handling

- **`SubmitPlayer` error or timeout**: Bricks logs the failure and continues —
  that player is not matched for this round, and subsequent decisions proceed
  normally. Failed calls are counted and traced on Bricks' side (see
  *Observability*); keep your error rate low, because each failure costs a
  player its match round.
- **Your `SyncPool` stream breaks**: Bricks reconnects and resyncs as described
  above. Your side should tolerate a re-pushed current pool (same or newer
  version) on a fresh stream, and submissions arriving against your last known
  view during the outage.
- **Your service restarts**: expected to be survivable — start with an empty
  view, apply the resync Bricks pushes, and decide. Bricks' guardrail covers
  any decisions made against a partial view.
- **Slow decisions**: no per-call deadline exists; a hanging call holds that
  player's decision until Bricks shuts down. Bound your own work and prefer a
  timely error over a hang.

## Observability expectations

Bricks and your service share one trace: **every `SubmitPlayer` and `SyncPool`
RPC carries Bricks' W3C trace context** (`traceparent` metadata) — the unary
call joins the trace of the decision that issued it, and the stream joins its
long-lived stream-generation trace. Your implementation SHOULD:

- **Propagate incoming trace context**: extract `traceparent` from each RPC
  and start your decision spans as children of it, so a player's journey is
  one trace across the Bricks/external boundary.
- **Emit your own decision spans and metrics**: at minimum, a span per
  decision (player id, pool version decided against, outcome) and metrics for
  matched players, decision latency, and errors. Operators correlate the two
  sides' telemetry to answer "where did this player's decision spend its
  time."

What Bricks emits, for reference (all namespaced `bricks.matchmaking.`):

- **Spans**: `matchmaking.decide` per decision (player, pool version, outcome
  `accepted` / `rejected:<reason>` / `error`), with a child
  `matchmaking.external.submit` carrying the contract payload out (player id,
  region, latency, queued-at — deliberately not the player's address, a
  contact string) and the proposal's match id and placement count back;
  `matchmaking.pool.sync` per sync-stream generation with reconnect/resync
  events, and `matchmaking.pool.push` per pool push tagged with the version
  the service received.
- **Metrics**: `players.matched` (counter), `time_to_match` (histogram,
  enqueue→publish), `guardrail.rejections` (counter by reason),
  `external.call_errors` (counter by rpc: submit/sync), `pool.version_lag`
  (histogram — the staleness of your view at decision time), and
  `decision.duration` (histogram).

Bricks' export is gated by its `observability_enabled` config; when disabled,
the instrumentation runs as no-ops. Your service's observability is entirely
yours to configure.
