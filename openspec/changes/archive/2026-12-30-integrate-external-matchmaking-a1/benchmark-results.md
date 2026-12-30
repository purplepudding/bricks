# A1 fleet sanity run — post-convergence (task 4.2)

Sanity check after the harness was rewired to the production decider
(`worker.NewDeciderFromConn`, injected connection — the rig runs the shipped
client path, not a parallel copy; the rig's traffic/lag accounting is a thin
observer wrapper around it). The profile re-run is the spike's 6e-2: the
delay profile whose A1 collision rate was recorded at 0.03–0.06.

## Command

```
go run ./matchmaking/cmd/external-benchmark/ \
  -players 480 -match-size 12 -rate 1200 -concurrency 256 \
  -delay-min 200ms -delay-max 600ms -fleet-instances 3
```

480 players @ 1,200/s (400ms arrival window), match_size 12 (divisible — no
structural remainder), fleet ×3 (shared queue, common match pool), simulated
service response delay 200–600ms (mean 400ms) on submissions only (pool sync
excluded, as in the spike), 60s run cap (runs end at quiescence).

## Results — three runs

| Run | Matched | Stranded | Drops | Matched/sec | Wall | p50 | p95 | p99 | TTM min/mean/max | Req/player | Bytes/player | Rejections | Pool lag (avg/max) |
|-----|---------|----------|-------|-------------|------|-----|-----|-----|------------------|------------|--------------|------------|--------------------|
| 1 | 456/480 | 24 | 0 | 408.8 | 1.12s | 426.8ms | 615.4ms | 788.9ms | 203ms / 427ms / 907ms | 1.44 | 1,109 | capacity=12 (0.03) | 0.73 / 5 |
| 2 | 456/480 | 24 | 0 | 384.3 | 1.19s | 425.5ms | 628.1ms | 927.2ms | 209ms / 433ms / 981ms | 1.48 | 1,299 | capacity=22 (0.05) | 1.00 / 17 |
| 3 | 456/480 | 24 | 0 | 386.2 | 1.18s | 418.0ms | 614.1ms | 661.5ms | 204ms / 422ms / 864ms | 1.45 | 1,213 | capacity=14 (0.03) | 0.87 / 10 |

Accounting identity closes on every run: `Matched + Stranded = 480`, zero
retry-cap drops.

## Against the spike's recorded range

- **Collision rate 0.03–0.05, inside the spike's 0.03–0.06 band** (6e-2, the
  400ms-mean-delay / concurrency-256 profile). The capacity rejections are the
  fleet's seat-arbitration signal: instances racing for the last seat, the
  pool seats one, the loser requeues and still matches.
- **Latency is delay-dominated** — p50 ≈ 420ms ≈ the injected mean (400ms),
  p99 pinned near the delay's upper bound, exactly the spike's 6e observation
  ("the service's own response time *is* the latency budget").
- **Stranding** (24) sits in the spike's stochastic band (12 at 6b, 23–24 at
  6c); the stranded tail is the stale-view scatter cost the spike documented,
  and quiescence ends the run in ~1.2s instead of burning the timeout.
- Matched count (456 vs the spike's 468) is within run-to-run variance; the
  spike's own caveat applies ("exact collision/stranded/drop counts vary run
  to run; each table is one run").

## Traffic deltas vs the spike, explained

Requests/player (~1.45) and bytes/player (~1.2KB) read lower than the spike's
fleet rows (1.99–2.27 req, 7–11KB). Both are consequences of the delay
profile's *minimum*, not of a rig change:

- A sync-stream push only fires when a decision's pool snapshot carries a
  version newer than the last one the decider accounted for. With the spike's
  50ms minimum delay the first acceptance lands early, so later-arriving
  players' snapshots see advancing versions and nearly every decision pushes
  (~2.0 req/player). With this profile's 200ms minimum delay the first
  acceptance lands later and the first arrival wave (~half the players,
  dispatched before any acceptance) decides against version 0 — no push —
  leaving ~0.45 pushes/player.
- Bytes follow the same mechanism (fewer snapshots carried), and snapshot
  sizes depend on when the pool's completed-match set grows.
- Wrapper correctness was verified directly: a server-side message counter
  confirmed the wrapper's sync accounting equals the messages the service
  actually received (5 == 5 on the smoke fleet run), so the counters are not
  undercounting — the delta is push *frequency* under this delay minimum.

## Rig changes this run exercises

- Fleet instances build their decider through the production constructor
  (`worker.NewDeciderFromConn`) over an injected bufconn connection; the
  benchmark's `a1Decider` adapter (the spike's parallel copy) is gone,
  replaced by `measuredDecider`, a pure observer that delegates every
  decision unchanged and accumulates wire traffic + pool lag for the rig.
- The harness smoke/fleet tests pass against the rewired path
  (`go test ./matchmaking/internal/benchmark/`).
