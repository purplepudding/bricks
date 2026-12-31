# External Server Allocation — Implementer Guide

This guide is everything an external service implementer needs to build against
Bricks' external server allocation contract **without reading Bricks source**.
The contract surface itself lives in
[`api/proto/bricks/external/v1/allocator/allocator.proto`](../api/proto/bricks/external/v1/allocator/allocator.proto)
(package `bricks.external.v1.allocator`); this guide covers the semantics
around it: request/response semantics, the idempotency obligation, failure
handling, and observability expectations.

The player-facing side of the flow — how a match reaches allocation and how
players are told the result — is covered by the
[external matchmaking guide](external-matchmaking.md); the two contracts are
independent, and a deployment may implement allocation alone.

## Contract overview

Bricks delegates game-server placement to an external service implementing
**one** gRPC service — `ServerAllocatorService` — with **one** unary RPC:

| RPC | Shape | Purpose |
|-----|-------|---------|
| `AllocateServer` | unary | A completed match's identity and seated players go out; the match comes back with its allocated server endpoint. |

The design in one sentence: **full matches queue durably awaiting allocation;
the queue's allocation loop dequeues them and asks your service for a server
endpoint, which it attaches to the match and publishes to every seated
player.** Match composition is not your concern — players are already seated
by the time a request arrives (see the
[external matchmaking contract](external-matchmaking.md) for how matches are
built).

Enabling the contract is a deployment concern: a queue turns it on by
setting `allocator_addr` (an internal gRPC address) in its registry
configuration, and that queue's allocation loop calls the external service;
with the field empty the queue publishes completed matches without a server —
in that mode your service is never called. The contract is internal-network
traffic between Bricks and the allocator, never player-facing, so it carries
no HTTP annotations.

A reference implementation lives in the Bricks tree at
`matchmaking/internal/external/` (`ReferenceAllocator`: a round-robin pool of
endpoints that honours the idempotency obligation below). It is the canonical
example of the obligations below; it is not required reading, but it is a
working target.

## Message semantics

All messages are defined in the proto file. The fields an implementer works
with:

- **`AllocateServerRequest`** — one completed match awaiting allocation:
  - `match_id` — the match's identity. This is the **allocation key**: one
    server per match, and the idempotency obligation (below) hangs off it.
  - `players` — the seated players, as `PlayerInfo` from the external
    matchmaking contract (`id`, `address`, `latency_ms`, `region`,
    `queued_at_unix_ms`, and `external_data`). **Read-only input**: Bricks
    collected it; you consume it. Never expect to modify Bricks state
    through these fields. You may use them to place the match — region/
    latency-aware placement is exactly what the address and latency fields
    enable, and `external_data` is the player's opaque enrollment blob:
    Bricks never interprets it and rides it to seated players untouched,
    so it carries whatever the player's client supplied at enrollment. The
    roster itself is Bricks' authoritative state — do not echo it back or
    mutate it.
- **`AllocateServerResponse`** — the match back with its allocated server:
  - `match_id` — echoed from the request. Bricks verifies the response
    answers the allocation it issued and rejects mismatches.
  - `server` — the allocated endpoint: `name` (a human-meaningful server
    name) and `address` (the `host:port` the match connects to). The message
    is intentionally minimal and extensible; placement policy is entirely
    your concern.

There is no match roster in the response: Bricks holds the authoritative
roster; your service returns placement, not state.

## `AllocateServer` semantics

One unary call per match awaiting allocation. The obligations:

- **Idempotency obligation**: matches are delivered from Bricks' durable
  allocation queue **at least once** — a match can be requested more than
  once (queue redelivery, a worker restart with matches still queued, a
  retry after a failed call). Your service SHALL allocate **at most one
  server per `match_id`**: a repeated allocation request for a match you have
  already allocated MUST return the **already-allocated server**, not
  allocate a second one. `match_id` is the key; make your allocation
  records durable across your own restarts for the same reason.
- **Echo verification**: return the request's `match_id` unchanged. Bricks
  treats a mismatched echo as a protocol error and does not attach the
  server.
- **Read-only input**: the player fields are input only; place from them
  plus your own infrastructure knowledge.
- **No per-call deadline**: Bricks imposes none (mirroring the matchmaking
  contract). A hanging call holds that match's allocation in flight and
  extends the players' waits indefinitely. Bound your own work and prefer a
  timely error over a hang — see *Failure handling*.

## Failure handling

The allocation loop retries failed allocations with a bounded budget
(the queue's `allocation_retry_cap` — default 3) and then **dissolves**
the match:

- **Your error or a transport failure**: Bricks retries the allocation for
  that match. Failed calls are counted and traced on Bricks' side (see
  *Observability*); keep your error rate low, because every retry costs
  players their server wait.
- **Retry cap exhausted**: the match dissolves — it is **not** published and
  receives **no** server. Every seated player is returned to the matchmaking
  queue with a fresh wait budget and is informed of the dissolution on their
  open request stream; they will be matched again automatically. Dissolution
  is Bricks' signal that your service could not place the match.
- **Your service restarts**: expected to be survivable — after a restart,
  re-requested matches (queue redelivery) must still hit your idempotency
  records, or Bricks' at-least-once delivery could double-allocate a server.
- **Slow allocations**: no per-call deadline exists; bound your own work and
  prefer a timely error over a hang. In-flight allocation count is
  observable on Bricks' side, so a persistently slow service is visible to
  operators.

## Observability expectations

Bricks and your service share one trace: **every `AllocateServer` RPC carries
Bricks' W3C trace context** (`traceparent` metadata). Your implementation
SHOULD:

- **Propagate incoming trace context**: extract `traceparent` from each RPC
  and start your allocation spans as children of it, so a match's journey
  (queue → request → allocation → publish) is one trace across the
  Bricks/external boundary.
- **Emit your own allocation spans and metrics**: at minimum, a span per
  allocation (match id, outcome, allocated server) and metrics for
  allocations, allocation latency, and errors. Operators correlate the two
  sides' telemetry to answer "where did this match's server wait spend its
  time."

What Bricks emits, for reference (scope `matchmaking-allocator`,
instrument names under `bricks.matchmaking.`):

- **Spans**: `matchmaking.external.allocate` per allocation call, carrying
  the match id and player count out and the allocated server name back;
  `matchmaking.allocate.dissolve` per dissolved match (retry-cap
  exhaustion), naming the match.
- **Metrics**: `external.call_errors` (counter, rpc `allocate` — your call
  failures and transport failures), `allocation.duration` (histogram,
  call round-trip in milliseconds), `matches.dissolved` (counter — matches
  lost to retry exhaustion), and `allocation.in_flight` (up-down counter —
  the current backlog of allocations in flight; the signal for a persistently
  slow service).

Bricks' export is gated by its `observability_enabled` config; when disabled,
the instrumentation runs as no-ops. Your service's observability is entirely
yours to configure.

## Relationship to the matchmaking contract

The two external contracts are independent and composable:

- The [external matchmaking contract](external-matchmaking.md) decides match
  composition (who plays with whom) and pushes open-pool snapshots to the
  service that implements it.
- This contract places a **completed** match on a server. It is called only
  for matches the matchmaking side has already filled; it never sees partial
  rosters.

A deployment that implements both integrates two clients; a deployment that
implements only allocation gets server placement for matches built by Bricks'
local strategy. The guides cross-reference each other because the flows
compose: dissolution returns players to the matchmaking queue, and the next
match those players form goes through allocation again.