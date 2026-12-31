package benchmark_test

import (
	"context"
	"net"
	"testing"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/benchmark"
	"github.com/purplepudding/bricks/matchmaking/internal/external"
	"github.com/purplepudding/bricks/matchmaking/internal/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

const (
	smokePlayers     = 8
	smokeMatchSize   = 2
	smokeArrival     = time.Millisecond
	smokeConcurrency = 4
	smokeRunTimeout  = 10 * time.Second
)

// newBufconnConn serves srv over an in-process bufconn listener and returns
// a client connection dialed into it.
func newBufconnConn(t *testing.T, srv *grpc.Server) *grpc.ClientConn {
	t.Helper()

	lis := bufconn.Listen(1024 * 1024)
	go func() {
		_ = srv.Serve(lis)
	}()

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = conn.Close()
		srv.GracefulStop()
	})
	return conn
}

func smokeConfig() benchmark.Config {
	return benchmark.Config{
		Players:     smokePlayers,
		Arrival:     smokeArrival,
		MatchSize:   smokeMatchSize,
		Concurrency: smokeConcurrency,
		RunTimeout:  smokeRunTimeout,
		// Retry headroom: fleet seat races requeue losers; the cap must not
		// truncate the accounted-for assertion (the benchmark runs use the
		// worker's default cap, where exhaustion is a measured signal).
		MaxRetries: 20,
	}
}

const (
	fleetPlayers   = 24
	fleetMatchSize = 12
	fleetInstances = 3
)

// fleetInstancesUp stands up n independent reference-service replicas over
// bufconn and returns the fleet instances (decider + traffic counters) for
// RunFleet. The deciders open their pool-sync streams eagerly, so the
// caller's context bounds the setup.
func fleetInstancesUp(t *testing.T, ctx context.Context, n int) []benchmark.FleetInstance {
	t.Helper()
	instances := make([]benchmark.FleetInstance, 0, n)
	for i := 0; i < n; i++ {
		srv := grpc.NewServer()
		a1 := external.NewA1Server(fleetMatchSize)
		externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(srv, a1)
		conn := newBufconnConn(t, srv)
		// The fleet worker serves the harness's queue ("benchmark"); the
		// decider is built for the same queue so its external-call failure
		// metrics are attributed to it.
		decider, err := worker.NewDeciderFromConn(ctx, conn, "benchmark")
		require.NoError(t, err)
		measured := benchmark.NewMeasuredDecider(decider)
		instances = append(instances, benchmark.FleetInstance{Decider: measured, Stats: measured})
	}
	return instances
}

// TestHarness_SyncedPoolPlayersAccountedFor is the smoke run: the
// synced-pool pattern (unary submissions + client-streaming pool sync) runs
// under the fleet core — here with a single instance, the degenerate fleet —
// and the load generator drives the real worker (dispatcher + guardrail +
// shared pool) against the reference implementation over bufconn. Every
// submitted player is accounted for: seated in a published match or in an
// incomplete one (the terminal stranding of a finite fleet run — concurrent
// decisions on stale pool views scatter players across partial matches);
// none is lost, stuck in the queue, or dropped.
func TestHarness_SyncedPoolPlayersAccountedFor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	srv := grpc.NewServer()
	a1 := external.NewA1Server(smokeMatchSize)
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(srv, a1)
	conn := newBufconnConn(t, srv)

	// The fleet worker serves the harness's queue ("benchmark"); the decider
	// is built for the same queue so its external-call failure metrics are
	// attributed to it.
	decider, err := worker.NewDeciderFromConn(ctx, conn, "benchmark")
	require.NoError(t, err)
	measured := benchmark.NewMeasuredDecider(decider)

	result, err := benchmark.RunFleet(ctx, smokeConfig(), []benchmark.FleetInstance{
		{Decider: measured, Stats: measured},
	})
	require.NoError(t, err)
	assert.Equal(t, smokePlayers, result.Matched+result.Stranded,
		"every player is accounted for: matched or seated in an incomplete match")
	assert.Greater(t, result.LatencyP50, time.Duration(0))
}

// TestHarness_FleetAllPlayersAccountedFor is the fleet smoke run: independent
// matchmaker instances pull from one shared queue and arbitrate seat claims
// through one common match pool. Every submitted player is accounted for:
// seated in a published match or in an incomplete one. A finite fleet run can
// end with stranded players — concurrent decisions on stale pool views
// scatter players across partial matches, and compact fill completes only
// some of them — so the assertion is accounting, not an exact match count.
// The guardrail's capacity rejections from stale-view seat races are retried,
// not lost.
func TestHarness_FleetAllPlayersAccountedFor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg := benchmark.Config{
		Players:     fleetPlayers,
		Arrival:     time.Millisecond,
		MatchSize:   fleetMatchSize,
		Concurrency: 4,
		RunTimeout:  smokeRunTimeout,
		// Retry headroom: stale-view seat races requeue losers; the cap
		// must not truncate the accounting assertion (the benchmark runs
		// use the worker's default cap, where exhaustion is a measured
		// signal).
		MaxRetries: 20,
	}

	result, err := benchmark.RunFleet(ctx, cfg, fleetInstancesUp(t, ctx, fleetInstances))
	require.NoError(t, err)
	assert.Equal(t, fleetPlayers, result.Matched+result.Stranded,
		"every player is accounted for: matched or seated in an incomplete match")
	assert.GreaterOrEqual(t, result.Matched, int(fleetMatchSize), "at least one match publishes")
	assert.Greater(t, result.LatencyP50, time.Duration(0))

	// Per-player time-to-match accounts for the aggregate distribution.
	assert.GreaterOrEqual(t, result.LatencyMin, time.Duration(0))
	assert.LessOrEqual(t, result.LatencyMin, result.LatencyP50)
	assert.GreaterOrEqual(t, result.LatencyMean, time.Duration(0))
	assert.GreaterOrEqual(t, result.LatencyMax, result.LatencyP99)
}

// TestHarness_FleetStrandsRemainder verifies the remainder behavior: a player
// count not divisible by match_size can never seat everyone — at least one
// player waits for teammates that never arrive and is unmatched when the run
// ends. Stale-view scatter can additionally strand seated players in
// incomplete matches, so the assertion is accounting (every player is matched
// or stranded), not an exact match count; published matches are always full.
func TestHarness_FleetStrandsRemainder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg := benchmark.Config{
		Players:     fleetPlayers + 1, // 25 @ 12: full matches plus one remainder
		Arrival:     time.Millisecond,
		MatchSize:   fleetMatchSize,
		Concurrency: 4,
		RunTimeout:  500 * time.Millisecond,
		MaxRetries:  20, // retry headroom: race churn must not drop seatable players
	}

	result, err := benchmark.RunFleet(ctx, cfg, fleetInstancesUp(t, ctx, 2))
	require.NoError(t, err)
	assert.Equal(t, fleetPlayers+1, result.Matched+result.Stranded,
		"every player is accounted for: matched or seated in an incomplete match")
	assert.Less(t, result.Matched, fleetPlayers+1, "the remainder player can never fill a match")
	assert.Zero(t, result.Matched%fleetMatchSize, "published matches are always full")
	assert.Less(t, result.MatchRate, 1.0, "the remainder player is unmatched at the deadline")
}
