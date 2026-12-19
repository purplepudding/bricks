# External Matchmaking Benchmark Results (working notes)

Spike working notes for `add-external-matchmaking-api`. Winner selection is
out of scope for this change (see tasks.md workflow follow-up); this file
records the measured evidence and the qualitative implementer-burden scores.

## Methodology

- All four wire patterns (A1, A2, B, C) are served in-process over `bufconn`
  (no network noise) by the reference implementations in
  `matchmaking/internal/external/`, each backed by the same shared
  `poolMatchmaker` decision core (compact fill: seat into the fullest open
  match with room; open a new match when none has room). The benchmark
  measures the transport pattern, not different matchmakers.
- The load drives the **real** worker code paths: the concurrent dispatcher
  and the guardrail (membership / capacity / collision / not-seated, retry
  cap, rejection counters) from `matchmaking/internal/worker/`. B and C are
  driven through pattern-specific decider adapters in
  `matchmaking/internal/benchmark/` (worker-side batcher; shared bidi
  session), so the guardrail runs unchanged for every pattern.
- Metrics: players matched/sec, enqueue→MatchFound latency p50/p95/p99
  (wait time is preserved across re-enqueues, so a rejected player's latency
  includes its retries), gRPC requests and proto-encoded bytes per player
  (unary calls and stream messages), guardrail rejections by reason, and A1
  pool version lag at decision time (worker pool version minus the last
  version pushed to the service).
- Runner: `matchmaking/cmd/external-benchmark/`. Load profile per D7: fixed
  player count, fixed arrival rate, `match_size` 2.

## Results

### Profile 1 — default (400 players @ 2ms arrival, concurrency 8, batch 8 / 10ms wait)

| Pattern | Matched | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections | Pool lag (avg/max) |
|---------|---------|-------------|------|-----|-----|-----|------------|--------------|------------|--------------------|
| A1 | 400/400 | 454.5 | 880ms | 2.21ms | 2.56ms | 2.79ms | 2.00 | 9,572 | 0 | 1.00 / 1 |
| A2 | 400/400 | 451.7 | 886ms | 2.21ms | 2.64ms | 2.94ms | 1.00 | 9,572 | 0 | n/a |
| B  | 400/400 | 457.3 | 875ms | 7.10ms | 13.28ms | 13.61ms | 0.20 | 1,933 | 0 | n/a |
| C  | 400/400 | 455.1 | 879ms | 2.17ms | 2.55ms | 2.71ms | 2.00 | 9,572 | 0 | n/a |

### Profile 2 — scale (1000 players @ 2ms arrival, concurrency 16, batch 8 / 10ms wait)

| Pattern | Matched | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections | Pool lag (avg/max) |
|---------|---------|-------------|------|-----|-----|-----|------------|--------------|------------|--------------------|
| A1 | 1000/1000 | 438.8 | 2.28s | 2.62ms | 4.01ms | 5.11ms | 1.96 | 23,200 | 0 | 1.00 / 3 |
| A2 | 1000/1000 | 453.0 | 2.21s | 2.19ms | 3.10ms | 3.41ms | 1.00 | 24,101 | 0 | n/a |
| B  | 1000/1000 | 451.3 | 2.22s | 8.16ms | 13.78ms | 14.36ms | 0.20 | 4,873 | 0 | n/a |
| C  | 1000/1000 | 452.5 | 2.21s | 2.16ms | 3.03ms | 3.30ms | 2.00 | 24,101 | 0 | n/a |

### Observations

- **Throughput** is arrival-rate-limited (~450/s at 2ms arrival) for every
  pattern; the patterns differ in per-player cost, not aggregate throughput
  at this load.
- **Bytes/player**: A1 ≈ A2 ≈ C — each carries a full pool snapshot per
  player, because the worker propagates the pool immediately on every
  acceptance (spec requirement) regardless of shape. B amortizes the pool
  across its batch: 4.9KB vs 24KB per player at 1000 players (~5x fewer
  bytes), and it grows sublinearly with pool size while the others grow
  linearly.
- **Requests/player**: A2 is the leanest (1.00); A1 and C pay ~2.00 (one
  submission plus one sync/pool message per player); B is 0.20 (one batch
  message per 8 players).
- **Latency**: A1/A2/C sit at p50 ≈ 2.2ms. B's batch window is its measured
  cost, exactly as D4 predicted: p50 ≈ 7–8ms, p99 ≈ 14ms (batch size 8 at
  500/s arrival fills in ~16ms, capped by the 10ms deadline).
- **Pool staleness (A1)**: version lag at decision time averages 1.0 (max 3
  at concurrency 16) — the service's view trails the worker by ~1 acceptance.
  The guardrail validated every proposal, so the staleness produced no
  rejections at these loads.
- **Rejections**: zero for all four patterns at both profiles. The shared
  core tracks its pending seats, so well-behaved implementations do not
  collide or double-seat; the guardrail's cost on these reference paths is
  zero. It remains the safety net for stale or misbehaving external
  implementations (the retry-cap drop path is exercised by the worker unit
  tests).
- **Match rate**: 100% for all patterns; no retry-cap drops.

### Caveats

- `bufconn` hides real-network effects (accepted for the spike; the
  winner-integration change revalidates over the real deployment).
- Single process; latency includes harness bookkeeping.
- Load-profile parameters (player count, arrival rate, concurrency, batch
  controls) are spike defaults, tunable via runner flags.

## Profile 3 — just over the breakdown point (12,000 players @ 1,200 players/sec)

Scaling exploration found the pre-fix seam plateaus at ~1k players/sec no
matter the player count (a 7k-player attempt at 3.5k/sec matched 100% but
stalled at ~1,050/sec effective with p99 2–3.7s and pool payloads growing to
~173KB/player). Per the spike direction, horizontal scaling is out of scope;
this profile benchmarks *just over* the knee instead, on the same (loaded)
32-core host for both runs so the comparison is apples-to-apples.

### Pre-fix (commit `025f8a1`)

| Pattern | Matched | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections | Pool lag (avg/max) |
|---------|---------|-------------|------|-----|-----|-----|------------|--------------|------------|--------------------|
| A1 | 12000/12000 | 341.2 | 35.2s | 9.56s | 19.7s | 20.9s | 1.48 | 140,198 | 0 | 1.00 / 2^64−1 (wrap) |
| A2 | 12000/12000 | 463.9 | 25.9s | 1.55s | 11.8s | 13.1s | 1.00 | 297,949 | 0 | n/a |
| B  | 12000/12000 | 543.4 | 22.1s | 545ms | 7.81s | 8.82s | 0.17 | 59,096 | 0 | n/a |
| C  | 12000/12000 | 326.3 | 36.8s | 3.91s | 21.1s | 23.3s | 1.67 | 194,892 | 0 | n/a |

Everything still matches (zero rejections), but effective throughput sits
below the arrival rate: the backlog grows unboundedly and p99 reaches 8–23s.
Bytes/player grows linearly with total decisions because the pool snapshots
never evict published matches. A1's lag "max" is a uint64 wrap (a concurrent
push moved the service ahead of the local snapshot), not real lag.

### Post-fix

| Pattern | Matched | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections | Pool lag (avg/max) |
|---------|---------|-------------|------|-----|-----|-----|------------|--------------|------------|--------------------|
| A1 | 12000/12000 | 913.7 | 13.1s | 941µs | 1.29ms | 1.39ms | 2.00 | 105 | 0 | 1.00 / 2 |
| A2 | 12000/12000 | 919.4 | 13.1s | 967µs | 1.28ms | 1.39ms | 1.00 | 105 | 0 | n/a |
| B  | 12000/12000 | 932.8 | 12.9s | 4.35ms | 7.96ms | 8.16ms | 0.12 | 72 | 0 | n/a |
| C  | 12000/12000 | 920.3 | 13.0s | 941µs | 1.23ms | 1.30ms | 2.00 | 105 | 0 | n/a |

The service now keeps up with the 1,200/sec arrival: p99 ≈ 1.4ms means no
queue buildup, and wall time ≈ the 10s arrival window plus ~3s of drain.
(The ~920 matched/sec is matched/wall including the arrival window — it is
not a service ceiling; the sub-millisecond p99 is the proof of keeping up.)
Bytes/player drops from 140–300KB to ~105B: snapshots now carry only matches
that can still be filled. B's p50 stays batch-window-dominated (4.4ms) as
D4 predicted.

### Fixes that produced the post-fix numbers

1. `worker.go` — `mergeAndSeatLocked` evicts a published match from the
   open-match index, so the pool propagated to external services stays
   bounded by in-flight/partial matches instead of growing with every
   decision ever applied.
2. `poolmatchmaker.go` — the decision core no longer *adopts* full matches
   seen in pool snapshots (a full match can never be filled again), keeping
   the registry bounded by open work. Evicting full matches from the pending
   sheet was tried first but broke the "track proposed seats between
   confirmations" invariant (a stale snapshot re-adopted the evicted match
   and stranded its pending seats), so adoption-skip is the bounded form.
3. `deciders.go` — clamp the A1 version-lag metric at zero: concurrent
   decisions can push a newer version than the snapshot a decision carries,
   and the uint64 subtraction wrapped to 2^64−1.
4. `harness.go` — the match-wait loop also exits when the run deadline
   fires; previously a fired `runCtx` left the select permanently ready and
   the loop spun forever (this is what hung the smoke test once players were
   stranded).
5. `cmd/external-benchmark` — new `-rate` flag (players/sec) that scales the
   spike profile directly, overriding `-arrival`.

Caveat: absolute numbers were taken while a local LLM engine consumed ~13 of
32 cores; re-measure on an idle host before quoting ceilings. The
pre-fix/post-fix comparison is same-host and therefore meaningful.

## Qualitative implementer-burden scores (task 4.3)

Reference-implementation size (code lines, doc comments excluded, from
`matchmaking/internal/external/`):

| Component | LOC |
|-----------|-----|
| Shared decision core (`poolMatchmaker.go`) | 59 |
| `poolTracker` (shared by A1 and C) | 18 |
| A1 server | 27 |
| A2 server | 14 |
| B server | 18 |
| C server | 30 |

Per-pattern burden:

| Pattern | Impl LOC (server + shared state) | Lifecycle concepts an implementer must manage | Failure modes exercised |
|---------|----------------------------------|-----------------------------------------------|-------------------------|
| A2 | 14 | None — stateless unary; pool arrives with every request | Per-request failure → that player is skipped (worker continues) |
| B  | 18 | None server-side; worker-side batcher (assembly, deadline timer, flush races, response-to-player matching) | Batch failure fails the whole batch; batch window widens the invalid-match window |
| A1 | 27 + 18 tracker | Client-streaming RPC lifecycle: open, keep healthy, reconnect; last-snapshot + monotonic version tracking; version-gap resync | Stream break → stale view (guardrail validates); missed updates heal on the next snapshot |
| C  | 30 + 18 tracker | Long-lived bidi session: establishment, multiplexing player and pool messages, ordered processing, response-to-player matching, reconnect/resume | Session break fails every in-flight submission on it; requires re-establishment and resync |

Burden ranking (least → most): **A2 < B < A1 < C**.
