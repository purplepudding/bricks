package benchmark_test

import (
	"context"
	"net"
	"testing"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/benchmark"
	"github.com/purplepudding/bricks/matchmaking/internal/external"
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
		BatchSize:   4,
		MaxWait:     5 * time.Millisecond,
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

// fleetInstancesUp stands up n independent A2 service replicas over bufconn
// and returns the fleet instances (decider + traffic counters) for RunFleet.
func fleetInstancesUp(t *testing.T, n int) []benchmark.FleetInstance {
	t.Helper()
	instances := make([]benchmark.FleetInstance, 0, n)
	for i := 0; i < n; i++ {
		srv := grpc.NewServer()
		a2 := external.NewA2Server(fleetMatchSize)
		externalv1.RegisterExternalMatchmakingA2ServiceServer(srv, a2)
		conn := newBufconnConn(t, srv)
		decider := benchmark.NewA2Decider(externalv1.NewExternalMatchmakingA2ServiceClient(conn))
		instances = append(instances, benchmark.FleetInstance{Decider: decider, Stats: decider})
	}
	return instances
}

// TestHarness_AllPatternsPlayersAccountedFor is the smoke run (task 4.1):
// every wire pattern runs under the fleet core (D9) — here with a single
// instance, the degenerate fleet — and the load generator drives the real
// worker (dispatcher + guardrail + shared pool) against each reference
// implementation over bufconn. Every submitted player is accounted for:
// seated in a published match or in an incomplete one (the terminal
// stranding of a finite fleet run — concurrent decisions on stale pool
// views scatter players across partial matches); none is lost, stuck in
// the queue, or dropped.
func TestHarness_AllPatternsPlayersAccountedFor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// oneInstance runs one fleet instance of the pattern's interface through
	// the fleet core and asserts every submitted player is accounted for.
	oneInstance := func(t *testing.T, decider benchmark.FleetInstance) {
		t.Helper()
		result, err := benchmark.RunFleet(ctx, smokeConfig(), []benchmark.FleetInstance{decider})
		require.NoError(t, err)
		assert.Equal(t, smokePlayers, result.Matched+result.Stranded,
			"every player is accounted for: matched or seated in an incomplete match")
		assert.Greater(t, result.LatencyP50, time.Duration(0))
	}

	t.Run("A1", func(t *testing.T) {
		srv := grpc.NewServer()
		a1 := external.NewA1Server(smokeMatchSize)
		externalv1.RegisterExternalMatchmakingA1ServiceServer(srv, a1)
		conn := newBufconnConn(t, srv)

		decider, err := benchmark.NewA1Decider(ctx, externalv1.NewExternalMatchmakingA1ServiceClient(conn))
		require.NoError(t, err)
		oneInstance(t, benchmark.FleetInstance{Decider: decider, Stats: decider})
	})

	t.Run("A2", func(t *testing.T) {
		srv := grpc.NewServer()
		a2 := external.NewA2Server(smokeMatchSize)
		externalv1.RegisterExternalMatchmakingA2ServiceServer(srv, a2)
		conn := newBufconnConn(t, srv)

		decider := benchmark.NewA2Decider(externalv1.NewExternalMatchmakingA2ServiceClient(conn))
		oneInstance(t, benchmark.FleetInstance{Decider: decider, Stats: decider})
	})

	t.Run("B", func(t *testing.T) {
		srv := grpc.NewServer()
		b := external.NewBServer(smokeMatchSize)
		externalv1.RegisterExternalMatchmakingBServiceServer(srv, b)
		conn := newBufconnConn(t, srv)

		decider := benchmark.NewBDecider(externalv1.NewExternalMatchmakingBServiceClient(conn), 4, 5*time.Millisecond)
		oneInstance(t, benchmark.FleetInstance{Decider: decider, Stats: decider})
	})

	t.Run("C", func(t *testing.T) {
		srv := grpc.NewServer()
		c := external.NewCServer(smokeMatchSize)
		externalv1.RegisterExternalMatchmakingCServiceServer(srv, c)
		conn := newBufconnConn(t, srv)

		decider, err := benchmark.NewCDecider(ctx, externalv1.NewExternalMatchmakingCServiceClient(conn))
		require.NoError(t, err)
		oneInstance(t, benchmark.FleetInstance{Decider: decider, Stats: decider})
	})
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
	}

	result, err := benchmark.RunFleet(ctx, cfg, fleetInstancesUp(t, fleetInstances))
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

	result, err := benchmark.RunFleet(ctx, cfg, fleetInstancesUp(t, 2))
	require.NoError(t, err)
	assert.Equal(t, fleetPlayers+1, result.Matched+result.Stranded,
		"every player is accounted for: matched or seated in an incomplete match")
	assert.Less(t, result.Matched, fleetPlayers+1, "the remainder player can never fill a match")
	assert.Zero(t, result.Matched%fleetMatchSize, "published matches are always full")
	assert.Less(t, result.MatchRate, 1.0, "the remainder player is unmatched at the deadline")
}
