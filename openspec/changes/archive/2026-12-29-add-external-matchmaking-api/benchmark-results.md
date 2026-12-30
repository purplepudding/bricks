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
  player count, fixed arrival rate, `match_size` 2 (D9 supersedes this for
  the fleet profiles: `-match-size` 12). The runner also accepts a simulated
  external-service response delay (`-delay-min`/`-delay-max`), exercised in
  Profiles 4 and 6.
- From Profile 6 on, the **fleet is the core design** (D9): every pattern
  runs under N=3 independent matchmaker instances sharing one player queue
  and one common match pool. Runs end at **quiescence** (shared queue empty,
  nothing in flight, held across two 5ms ticks) instead of burning the run
  timeout, and report `Stranded` (players seated in incomplete matches that
  never published); the accounting identity is
  `Matched + Stranded + dropped + still-waiting = Players`.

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
- The C rows in Profiles 1–3 predate the C lockstep removal (see Profile
  4): at µs-scale service latency the serialization never bound, so the
  magnitudes stand, but C's request/byte counts and latency there reflect
  the lockstep adapter rather than the multiplexed pattern.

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

## Profile 4 — slow external service (50–150ms response delay)

The profiles so far assume a quick external service. Real ones probably
won't be: `-delay-min 50ms -delay-max 150ms` makes each submission
response wait a uniformly random duration in that range before deciding
(pool sync channels are excluded — they are push/apply paths with no
per-message response to slow down). Load: 6,000 players @ 1,200/sec,
match_size 2. Three runs on the same host: a no-delay control, the delay
at the old concurrency 16, and the delay at concurrency 192 — Little's
law asks for ~120 in-flight decisions at 1,200/sec × ~100ms mean service
time, so 192 leaves headroom. All three tables below are re-measured after
the C lockstep removal (the adapter now pipelines over one session); A1/A2/B
code is unchanged since the pre-removal run, so their deltas are same-host
variance.

### Control — no delay (concurrency 16)

| Pattern | Matched | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections | Pool lag (avg/max) |
|---------|---------|-------------|------|-----|-----|-----|------------|--------------|------------|--------------------|
| A1 | 6000/6000 | 846.4 | 7.09s | 1.29ms | 2.12ms | 2.98ms | 1.95 | 102 | 0 | 1.00 / 4 |
| A2 | 6000/6000 | 867.5 | 6.92s | 1.38ms | 1.92ms | 2.36ms | 1.00 | 104 | 0 | n/a |
| B  | 6000/6000 | 871.8 | 6.88s | 5.63ms | 9.94ms | 10.50ms | 0.12 | 71 | 0 | n/a |
| C  | 6000/6000 | 840.9 | 7.14s | 1.27ms | 1.79ms | 2.08ms | 1.99 | 104 | 0 | n/a |

### Delay (50–150ms) @ concurrency 16 — the profile that was healthy pre-delay

| Pattern | Matched | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections | Pool lag (avg/max) |
|---------|---------|-------------|------|-----|-----|-----|------------|--------------|------------|--------------------|
| A1 | 6000/6000 | 157.1 | 38.2s | 15.7s | 29.7s | 30.9s | 1.80 | 97 | 0 | 1.00 / 4 |
| A2 | 6000/6000 | 158.6 | 37.8s | 15.6s | 29.8s | 31.1s | 1.00 | 104 | 0 | n/a |
| B  | 6000/6000 | 153.9 | 39.0s | 16.2s | 30.8s | 32.0s | 0.13 | 72 | 0 | n/a |
| C  | 6000/6000 | 156.9 | 38.2s | 15.8s | 30.0s | 31.2s | 1.82 | 98 | 0 | n/a |

### Delay (50–150ms) @ concurrency 192 — concurrency scaled for the latency

| Pattern | Matched | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections | Pool lag (avg/max) |
|---------|---------|-------------|------|-----|-----|-----|------------|--------------|------------|--------------------|
| A1 | 6000/6000 | 815.5 | 7.36s | 101.5ms | 146.9ms | 150.7ms | 1.61 | 91 | 0 | 0.98 / 7 |
| A2 | 6000/6000 | 833.8 | 7.20s | 101.6ms | 146.8ms | 150.7ms | 1.00 | 103 | 0 | n/a |
| B  | 6000/6000 | 862.9 | 6.95s | 107.6ms | 150.3ms | 156.3ms | 0.12 | 71 | 0 | n/a |
| C  | 6000/6000 | 820.4 | 7.31s | 102.0ms | 146.2ms | 150.5ms | 1.60 | 91 | 0 | n/a |

### Observations

- **The delay is additive and unavoidable.** At concurrency 192, all four
  patterns' p50/p99 land at ~101–108ms/~150–156ms — exactly the injected
  range — so queueing is zero and the service's own response time *is* the
  latency budget. No pattern can remove it.
- **Throughput becomes concurrency-bound**: ceiling = in-flight decisions
  ÷ mean service time. At concurrency 16 all four patterns plateau at
  ~154–159/s ≈ 16 ÷ 0.1s, ~7.5× under the 1,200/s arrival. They still
  match 100% with zero rejections and zero drops — the queue absorbs the
  backlog and drains in ~38s — but p50/p99 reach ~16s/~31s. At 192 all
  four recover fully: 100% matched, wall ≈ arrival window + drain, p99
  pinned at the delay's upper bound.
- **B amortizes the delay across requests, not players.** B needs the
  same in-flight *player* count to sustain a rate (same ~154–159/s at 16;
  862.9/s at 192) but pays ~8× fewer delayed *requests* (0.12–0.13
  req/player vs 1.00–2.00) and the fewest bytes (71–72B). Its p50 carries
  the batch window on top of the service delay (107.6ms vs ~101ms).
- **C now pipelines like A1/A2 — the lockstep removal fixed the collapse.**
  Before the removal, one session with one decision in flight meant one slow
  decision blocked every player behind it: C ran at 9.8/s (concurrency 16)
  and 9.7/s (concurrency 192) with only 19.6%/9.7% matched before timeout.
  The adapter is now lockstep-free — a sender and a receiver goroutine per
  session, waiters keyed by player ID, submissions pipelined with no
  client-side locking — and C matches 100% everywhere: 840.9/s control,
  156.9/s at c16 (on the same ~160/s concurrency-boundary ceiling as the
  rest), 820.4/s at c192 with p50/p99 at 102ms/150ms, inside the injected
  delay range exactly like A1/A2. Zero guardrail rejections in every run,
  even at 192-way concurrency: for a well-behaved external service the
  guardrail stays a safety net, not a bottleneck.
- **Pool freshness is unaffected.** A1's version lag stayed at avg ~1.0
  (max 4–7) with the delay on — the sync stream is a separate push path,
  and submission latency does not touch it.

### Caveats

- The pre-removal C delay numbers (9.8/s @ c16, 9.7/s @ c192, 19.6%/9.7%
  matched) live only in git history; they measured the lockstep adapter,
  not the pattern.
- The delay simulates submission-response latency only; pool sync channels
  are excluded by design.
- Same loaded-host caveat as Profile 3 (local LLM engine consuming ~13 of
  32 cores); comparisons are same-host.

## Profile 5 — fleet: 3 independent matchmaker instances, one shared pool

> **Superseded framing (see Profile 6).** This profile treated the fleet as a
> fifth pattern alongside A1/A2/B/C single-instance runs. The fleet is now the
> *core design* every pattern runs under (D9), and the standalone "Fleet" row
> is gone. The fleet-row numbers below also predate the quiescence end and the
> `Stranded` metric: the 30s wall / 15.6 matched/s delay row measured the
> stranded tail waiting out the run timeout, not throughput. Profile 6
> re-measures everything under the corrected framing.

The profiles so far run one worker against one external service. The fleet
pattern simulates real-world external matchmaking: **3 independent
matchmaker instances** — each a real worker + A2 service replica with its
own decision core (and possibly-stale pool view) — pulling from **one shared
player queue** and arbitrating seat claims through **one common match pool**
(`SharedMatchPool`, the source of truth; completed matches stay visible so
stale proposals can see they are full). Match ids are uuids, so identifiers
never collide across instances.

The guardrail's capacity rejections fire **naturally** here — no synthetic
fallible proposals: when instances X and Y both propose to fill the last
seat of a match, the pool seats the first and rejects the second (seat
already claimed), and the loser's player is returned to the queue under the
existing retry semantics (re-enqueue preserving `CreatedAt`, per-worker cap
`defaultMaxRetries = 3`, then dropped as timed out). Seat collisions count
under the existing `capacity` reason; `collision` stays reserved for
in-flight player claims.

Load: 480 players @ 1,200/sec, match_size 12 (divisible — no structural
remainder), 3 instances, 30s run timeout. A 24-player smoke (one match per
instance) matched 24/24 on every pattern including Fleet, zero rejections.
Commands: control `-players 480 -match-size 12 -rate 1200 -concurrency 16
-run-timeout 30s`; the delay run adds `-concurrency 64 -delay-min 50ms
-delay-max 150ms` (64 per instance = 192 aggregate in-flight, the Profile 4
Little's-law equivalent split across the fleet).

### Control — no delay (concurrency 16/instance)

| Pattern | Matched | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections | TTM min/mean/max |
|---------|---------|-------------|------|-----|-----|-----|------------|--------------|------------|------------------|
| A1 | 480/480 | 833.3 | 576ms | 7.20ms | 13.46ms | 13.92ms | 1.98 | 357 | 0 | 218µs / 7.01ms / 14.08ms |
| A2 | 480/480 | 850.6 | 564ms | 7.04ms | 13.11ms | 13.55ms | 1.00 | 363 | 0 | 233µs / 6.80ms / 13.84ms |
| B  | 480/480 | 874.2 | 549ms | 9.40ms | 17.16ms | 18.27ms | 0.12 | 119 | 0 | 364µs / 9.25ms / 18.73ms |
| C  | 480/480 | 851.8 | 564ms | 6.88ms | 12.92ms | 13.48ms | 2.00 | 363 | 0 | 137µs / 6.66ms / 13.69ms |
| Fleet | 480/480 | 928.8 | 517ms | 7.17ms | 21.57ms | 37.24ms | 1.05 | 11,425 | capacity=25 (0.05) | 446µs / 8.12ms / 40.05ms |

### Delay (50–150ms) @ concurrency 64/instance — collisions become the headline

| Pattern | Matched | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections | TTM min/mean/max |
|---------|---------|-------------|------|-----|-----|-----|------------|--------------|------------|------------------|
| A1 | 480/480 | 539.2 | 890ms | 197.2ms | 314.3ms | 353.2ms | 1.62 | 259 | 0 | 67.5ms / 202.3ms / 370.8ms |
| A2 | 480/480 | 542.7 | 884ms | 193.3ms | 306.3ms | 345.1ms | 1.00 | 326 | 0 | 65.9ms / 193.4ms / 363.3ms |
| B  | 480/480 | 603.3 | 796ms | 192.4ms | 285.6ms | 301.3ms | 0.12 | 123 | 0 | 56.4ms / 187.4ms / 305.8ms |
| C  | 480/480 | 559.8 | 857ms | 181.6ms | 290.9ms | 330.0ms | 1.64 | 267 | 0 | 55.4ms / 183.4ms / 349.5ms |
| Fleet | 468/480 (97.5%) | 15.6 | 30.0s (timeout) | 148.1ms | 403.3ms | 617.3ms | 1.76 | 14,245 | capacity=370 (0.77) | 52.1ms / 186.3ms / 728.0ms |

### Observations

- **The control already fires collisions.** With no delay at all, the 3
  instances racing for the last seat of a match produced 25 capacity
  rejections (rate 0.05) — consistent with ~25 players needing one retry
  each (req/player 1.05) — and every one of them still matched. Fleet
  throughput (928.8/s) beat every single-instance pattern: 3 decision cores
  working the same queue in parallel.
- **Delay turns collisions into the headline.** With the 50–150ms stale
  window, 370 capacity rejections (rate 0.77). 3 players exhausted the
  per-worker retry cap and were dropped as timed out (`proposal retry cap
  exhausted ... reason=capacity attempts=3`); the remaining 9 could not
  complete a 12-seat match, so the run ended at 468/480 (39 full matches)
  with 12 unmatched — 3 dropped + 9 stranded — after burning the full 30s
  run timeout.
- **Fleet's delay-run matched/sec (15.6) is not a throughput measurement**
  — it is 468 players over the full timeout window. The single-instance
  patterns finished in under 1s; the fleet's wall time is dominated by the
  stranded remainder waiting out the timeout.
- **Tail latency is the price of arbitration.** Fleet p95/p99 (21.6ms /
  37.2ms in the control) sit above A1/A2/C because capacity losers requeue
  and retry; the retry cap bounds it. TTM max (40ms control / 728ms delay)
  includes those requeue rounds.
- **Bytes/player is the pool-as-truth price.** Fleet carries 11–14KB per
  player: the shared pool retains completed matches (so stale proposals can
  see them full) and every proposal ships a pool snapshot. Single patterns
  ship 0.1–0.4KB.

### Caveats

- Player counts should divide evenly by match_size; a structural remainder
  (e.g. the default 400 @ 12 → 4 stranded) waits out the full run timeout
  and inflates wall time.
- Per-worker retry caps mean a losing player can be re-enqueued once per
  instance before dropping — at-least-once across the fleet. Exact
  collision counts vary run to run; the numbers above are one run each.
- Same loaded-host caveat as Profiles 3–4 (~21 of 32 cores busy);
  comparisons are same-host.

## Profile 6 — fleet as the core: every interface, quiescence end, higher concurrency

Two structural changes since Profile 5, then the measurements.

**Fleet is the core design (D9).** A1, A2, B and C are the interface between
the core code and the external service — the decider adapter each of the 3
fleet instances holds — not different matchmakers. Every pattern in this
profile runs under the same fleet: 3 independent workers (real guardrail +
dispatcher), one shared player queue, one common match pool, uuid match ids.
The benchmark measures the interface, not the match policy.

**Quiescence end + `Stranded` metric.** Profile 5's fleet delay row (468/480
at 15.6/s over a 30s wall) was a timeout-burn artifact: the stranded tail
waited out the full run timeout. Diagnosis found the stranding is a property
of the stale-view design — under concurrency the first in-flight wave all
snapshots an empty pool, the service opens scattered one-player matches, and
a partial match that never fills never publishes. The stranded players are
seated but unreachable, so waiting longer cannot match them. The runner now
ends a run at **quiescence** (queue empty, nothing in flight, held across two
5ms ticks) and reports `Stranded` explicitly. This required a real fix:
accepted players and pool-rejected players were never unmarked from the
worker's `inFlight` map (field doc: "dequeued players awaiting a decision"),
so quiescence could never be observed; both paths now release the claim.
Every run's accounting identity closes:
`Matched + Stranded + dropped (+ still-waiting) = Players`.

Load: 480 players @ 1,200/s, match_size 12, fleet ×3, 30s timeout for 6a/6b
(same config as Profile 5's delay run); 6c raises per-instance concurrency to
256; 6d scales the rate to 7,200/s (2,400 players) and compares c64 vs c256
to measure the concurrency-bound regime. Little's law: in-flight demand =
rate × mean service time (~100ms with the 50–150ms delay); cap = 3 ×
concurrency. Commands: `6a` control (c16, no delay); `6b` delay (c64); `6c`
delay (c256); `6d` 2,400 @ 7,200/s with delay at c64 and c256; `6e` the
480-player load with the delay scaled 4× (200–600ms) and 8× (400–1200ms),
at c64 and (4× only) c256.

### 6a control — no delay (concurrency 16/instance)

| Pattern | Matched | Stranded | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections | TTM min/mean/max |
|---------|---------|----------|-------------|------|-----|-----|-----|------------|--------------|------------|------------------|
| A1 | 480/480 | 0 | 925.7 | 519ms | 8.33ms | 31.3ms | 36.5ms | 2.27 | 11,386 | capacity=94 (0.20) | 344µs / 11.3ms / 40.9ms |
| A2 | 468/480 | 12 | 885.7 | 528ms | 6.98ms | 17.4ms | 35.2ms | 1.05 | 11,459 | capacity=25 (0.05) | 423µs / 7.8ms / 38.7ms |
| B  | 480/480 | 0 | 817.2 | 587ms | 14.5ms | 42.9ms | 53.9ms | 0.31 | 3,393 | capacity=120 (0.25) | 529µs / 18.1ms / 67.6ms |
| C  | 480/480 | 0 | 900.0 | 533ms | 6.84ms | 15.0ms | 26.2ms | 2.05 | 11,152 | capacity=13 (0.03) | 284µs / 7.5ms / 40.3ms |

### 6b delay (50–150ms) @ concurrency 64/instance

| Pattern | Matched | Stranded | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections | TTM min/mean/max |
|---------|---------|----------|-------------|------|-----|-----|-----|------------|--------------|------------|------------------|
| A1 | 468/480 | 12 | 656.5 | 713ms | 111.0ms | 230.3ms | 284.1ms | 1.99 | 7,094 | capacity=56 (0.12) | 51.8ms / 120.5ms / 388.9ms |
| A2 | 468/480 | 11 | 440.3 | 1.06s | 149.1ms | 403.9ms | 514.7ms | 1.70 | 13,248 | capacity=338 (0.70) | 53.2ms / 183.3ms / 626.2ms |
| B  | 468/480 | 11 | 472.4 | 991ms | 157.8ms | 407.6ms | 566.1ms | 0.37 | 2,867 | capacity=317 (0.66) | 55.4ms / 190.3ms / 697.8ms |
| C  | 468/480 | 12 | 633.0 | 739ms | 114.9ms | 211.1ms | 265.1ms | 1.98 | 7,168 | capacity=54 (0.11) | 52.4ms / 120.2ms / 315.5ms |

Two players dropped at the retry cap (`player-226`, `player-103`); the other
two patterns' identities close without drops (A2: 468+11+1, B: 468+11+1).
Compare Profile 5's fleet delay row (468/480 at 15.6/s, 30s wall): same load,
same matched count — but now every pattern finishes in ~0.7–1.1s and the
matched/sec is honest.

### 6c high-concurrency delay @ concurrency 256/instance (cap 768)

| Pattern | Matched | Stranded | Matched/sec | Wall | p50 | p95 | p99 | Req/player | Bytes/player | Rejections |
|---------|---------|----------|-------------|------|-----|-----|-----|------------|--------------|------------|
| A1 | 468/480 | 12 | 657.0 | 712ms | 116.7ms | 208.3ms | 264.1ms | 1.96 | 6,780 | capacity=56 (0.12) |
| A2 | 456/480 | 23 | 443.0 | 1.03s | 144.4ms | 397.2ms | 528.2ms | 1.77 | 13,759 | capacity=372 (0.78) |
| B  | 468/480 | 12 | 442.4 | 1.06s | 152.8ms | 504.5ms | 600.3ms | 0.39 | 3,419 | capacity=327 (0.68) |
| C  | 456/480 | 24 | 624.5 | 730ms | 113.1ms | 223.4ms | 279.7ms | 1.98 | 6,967 | capacity=58 (0.12) |

Little's law: demand ≈ 1,200/s × 100ms ≈ 120 in-flight « cap 768, so the cap
does not bind — throughput is essentially identical to 6b (A1 657.0 vs 656.5;
C 624.5 vs 633.0). Raising the cap at a latency-bound profile changes
nothing; the service's own response time is the ceiling.

### 6d rate-scaled delay: 2,400 players @ 7,200/s — the concurrency-bound regime

Demand ≈ 7,200/s × 100ms ≈ 720 in-flight. At c64 (cap 192) it exceeds the
cap; at c256 (cap 768) it does not.

| Pattern | c64 matched | c64 matched/sec | c64 p50 | c64 p99 | c64 drops | c256 matched | c256 matched/sec | c256 p50 | c256 p99 | c256 drops |
|---------|-------------|-----------------|---------|---------|-----------|--------------|------------------|----------|----------|------------|
| A1 | 2388/2400 | 863.3 | 632.7ms | 2.08s | 2 | 2388/2400 | 2343.7 | 124.4ms | 420.8ms | 0 |
| A2 | 2376/2400 | 800.6 | 543.1ms | 2.07s | 13 | 2388/2400 | 1509.0 | 155.1ms | 708.2ms | 9 |
| B  | 2388/2400 | 863.4 | 342.9ms | 1.42s | 8 | 2364/2400 | 1296.8 | 142.3ms | 552.9ms | 11 |
| C  | 2388/2400 | 1144.4 | 379.7ms | 1.31s | 0 | 2388/2400 | 2269.3 | 120.3ms | 363.4ms | 0 |

Full 6d detail (c64: walls 2.09–2.97s, capacity rates 0.40–0.80, bytes/player
up to 89.8KB for A2; c256: walls 1.02–1.82s, capacity rates 0.29–0.75,
stranded 3–25, A1 pool lag avg 1.89 / max 35). Every accounting identity
closes: c64 A2 2376+11+13, B 2388+4+8; c256 A2 2388+3+9, B 2364+25+11 =
2400.

### 6e — delay scaling: does the A1/C lead widen with more delay?

Profile 6's delay runs put A1 and C ahead of A2 and B (6b: 656.5/633.0 vs
440.3/472.4 matched/sec). Is that a transport-speed advantage or a
**stale-window** advantage — and does more delay widen it? Mechanism first:
A1's pool-sync stream and C's session-multiplexed pool updates are push/apply
paths that sit *outside* the `-delay` knob, so the service decides against a
view that is fresh at decision time. A2 and B carry the pool *inside* the
(delayed) request: by the time the response returns and the decision applies,
their snapshot is as stale as the delay window. In a fleet, staleness converts
into seat races (6b: A2/B reject at 0.66–0.70 vs A1/C at 0.11–0.12) and every
loser pays the full delay again on retry — so churn compounds with D. Profile
4 is the control case: single-worker, no seat races, all four patterns equal
under the same delay, zero rejections everywhere.

Runs: 480 @ 1,200/s, match_size 12, fleet ×3. 4× delay (200–600ms, mean
400ms) at c64 and c256; 8× delay (400–1200ms, mean 800ms) at c64. At c64 the
cap binds at both scales (in-flight demand ≈ rate × mean delay ≈ 480/960 »
192); at c256-4× it does not (480 « 768), isolating the staleness effect from
cap contention. The table is the matched/sec lead ratio against rejection
rates:

| Delay (mean) | Regime | A1/A2 | C/B | A2/B rejection rate | A1/C rejection rate |
|---|---|---|---|---|---|
| 100ms (6b) | c64, cap inert | 1.49× | 1.34× | 0.66–0.70 | 0.11–0.12 |
| 400ms (6e-1) | c64, cap binds | 1.77× | 1.81× | 0.59–0.67 | 0.28–0.29 |
| 400ms (6e-2) | c256, cap inert | 2.62× | 2.79× | 0.69–0.70 | 0.03–0.06 |
| 800ms (6e-3) | c64, cap binds | 2.07× | 1.95× | 0.56–0.70 | 0.27–0.31 |

- **The lead widens — from ~1.3–1.5× to ~1.8–2.8×.** The cleanest read is
  6e-2 (cap inert, pure staleness): A1/C collisions fall to 0.03–0.06 while
  A2/B stay pinned at ~0.70 — a 12–24× gap. Two channels drive it: the
  staleness gap grows with D (A2/B's snapshot is D-old at decision time;
  A1/C's stays fresh at any D), and retry cost scales with D (each collision
  pays the full delay again — A2/B wall time doubles at 4×, 3.2s vs A1/C's
  1.8s, and p99 diverges from 2.2s vs 1.5s to 5.4s vs 3.2s at 8×).
- **The collision *rate* saturates; the lead keeps widening anyway.** A2/B's
  rejection rate plateaus at 0.56–0.70 across every delay scale — once
  staleness ≫ match-fill timescale, every contested proposal collides and
  there is no further room to grow. The widening past saturation comes from
  retry cost and completion, not the rate.
- **Completion is the third channel.** At 4×, A2/B lose 3–4 players to the
  retry cap (attempts exhausted) while A1/C lose zero; at 8×, A2 loses 2.
  A2/B players cannot survive the churn; A1/C barely collide in the first
  place. Accounting closes on every 6e run (e.g. 6e-2: A2 468+9+3, B
  468+8+4, A1 468+12, C 456+24 = 480).
- **The cap-binding regime shifts what "lead" means.** At c64 + 8× delay every
  pattern is dequeue-bound, so the matched/sec ratio compresses (2.07× vs
  2.62× cap-inert) — the lead migrates to tail latency and drops. And p50 is
  delay-dominated for everyone (all patterns pay the ~400–800ms mean), so
  the gap is always clearest in p99 / collisions / throughput, least in p50.

**Caveat — the widening is partly a property of the delay model, and this
matters more as D grows.** The benchmark excludes pool sync from the delay at
*any* D, so A1/C's view stays fresh no matter how large D gets while A2/B's
staleness grows linearly. Under an "everything is slow" reality (sync applies
slowly too), A1/C's view would also be D-old and the lead would shrink —
possibly vanish. "More delay → bigger lead" holds within this model;
extrapolating to production is conditional on the slowness sitting in decision
processing, not the whole path. Plus the standing caveats: one run each,
loaded host, and A1/C rejection counts are noisy between runs (56 at 6c vs 14
at 6e-2).

### Observations

- **The fleet core fires capacity rejections under every interface, control
  included.** Even with no delay at all (6a), the 3 instances racing for the
  last seat of a match produced 13–120 capacity rejections per pattern (rate
  0.03–0.25) — the guardrail's capacity rejection *is* the fleet's seat
  arbitration signal, and every loser still matched via retry. The interface
  differences survive the fleet core unchanged: B remains cheapest in
  bytes/requests (0.31–0.39 req/player, ~3KB), C pipelines, A2 stays
  stateless (1.00–1.77 req/player).
- **Quiescence end makes the delay measurements fair.** Every Pattern 6 run
  ends in 0.7–2.8s instead of burning a 30s timeout on the stranded tail, so
  matched/sec is now a real throughput number (440–925/s at 1,200/s arrival).
  The old Profile 5 fleet row's 15.6/s was an artifact, not a ceiling.
- **Stranding is stochastic, not pattern-specific.** 6a: only A2 stranded 12;
  6b: all four stranded 11–12; 6c: A2/C stranded 23–24 while A1/B stranded
  12. Same fleet core, same load — the difference is the race interleaving of
  that one run. Early-publishing partial matches after a match-age timeout is
  the production remedy (tasks.md follow-up); the benchmark measures the
  stranding rather than papering over it.
- **Concurrency binds only when in-flight demand exceeds the cap.** 6b vs 6c
  (demand ~120 « both caps): identical throughput — the cap is inert when
  latency-bound. 6d (demand ~720): at c64 the cap binds — throughput 800–
  1144/s « 7,200/s demand, p99 ~2.1s, wall 2.1–3.0s of backlog drain; at
  c256 it does not — throughput jumps 2–3× (1,297–2,344/s), p50 drops
  633ms→124ms (A1), wall ≈ arrival window + drain. Sizing dispatcher
  concurrency against the service's stale window (rate × latency) is the
  lever; above that, extra concurrency buys nothing.
- **Retry-cap drops are the price of stale-view churn, and they do not shrink
  with concurrency.** 6d drops: 2/13/8/0 at c64 vs 0/9/11/0 at c256 —
  comparable totals (~20–23 per run), stochastic per pattern. A player drops
  when it loses the seat race 3 times (`defaultMaxRetries`), and the churn
  comes from the fleet core + delay, not from the cap size. What concurrency
  buys is throughput and latency, not fewer drops.
- **Bytes/player grows with backlog.** A2: 13.2KB/player at 6b, 74.0KB at
  6d-c256, 89.8KB at 6d-c64 — the pool-as-truth snapshot ships every open and
  completed match, so under backlog the open-match set (and every snapshot)
  grows. B stays ~2.9–11.9KB (batch amortization). This is the pool-as-truth
  price measured at scale, consistent with Profile 5's 11–14KB.
- **A1/C's lead is a stale-window advantage, not transport speed — and it is
  conditional.** Under fleet + delay, A1/C decide against fresh pool views
  (sync path outside the delay) and collide 6–24× less than request-carried
  A2/B; retries then pay the full delay again, so churn compounds (6e: the
  lead roughly doubles from 1× to 4× delay). But it is throughput/latency
  only — B still wins on bytes and requests — it is conditional on the delay
  model (a slow-*everything* service shrinks it), and it is paid for in
  implementer burden (A2 < B < A1 < C) and failure-mode cost (C's single
  session fails every in-flight submission on a break; A1's stream heals on
  the next snapshot). For winner selection, weigh it as: A1/C win latency
  under realistic decision-latency; B/A2 win cost and simplicity.

### Caveats

- Same loaded-host caveat as Profiles 3–5 (~21 of 32 cores busy); comparisons
  are same-host. Exact collision/stranded/drop counts vary run to run; each
  table is one run.
- The delay simulates submission-response latency only; pool sync channels
  are excluded by design. That flatters A1/C, and increasingly so as D grows
  (6e): under an "everything is slow" service their views would also go stale
  and the lead would shrink.
- Player counts divide evenly by match_size 12; a structural remainder strands
  (now cheaply — quiescence ends the run instead of burning the timeout).
- `bufconn`, single process; the winner-integration change revalidates over
  the real deployment.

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
| C server | 75 |

Per-pattern burden:

| Pattern | Impl LOC (server + shared state) | Lifecycle concepts an implementer must manage | Failure modes exercised |
|---------|----------------------------------|-----------------------------------------------|-------------------------|
| A2 | 14 | None — stateless unary; pool arrives with every request | Per-request failure → that player is skipped (worker continues) |
| B  | 18 | None server-side; worker-side batcher (assembly, deadline timer, flush races, response-to-player matching) | Batch failure fails the whole batch; batch window widens the invalid-match window |
| A1 | 27 + 18 tracker | Client-streaming RPC lifecycle: open, keep healthy, reconnect; last-snapshot + monotonic version tracking; version-gap resync | Stream break → stale view (guardrail validates); missed updates heal on the next snapshot |
| C  | 75 + 18 tracker | Long-lived bidi session: establishment, sender/receiver goroutine pair (streams forbid concurrent Send/Recv), waiter table keyed by player ID, reconnect/resync | Session break fails every in-flight submission on it (kill signal propagates stream death); requires re-establishment and resync |

Burden ranking (least → most): **A2 < B < A1 < C**.
