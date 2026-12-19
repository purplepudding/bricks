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
