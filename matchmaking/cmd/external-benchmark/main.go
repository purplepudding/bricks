// Command external-benchmark runs the external-matchmaking benchmark: every
// wire pattern (A1, A2, B, C) runs under the fleet core (D9) — N independent
// matchmaker instances (each a real worker + one reference-service replica
// over bufconn, so each holds its own decision core and possibly-stale pool
// view) pulling from one shared player queue and arbitrating seat claims
// through one common match pool. A1, A2, B and C are the interface between
// the core code and the external service; the benchmark measures the
// interface under an identical core, not different matchmakers: all four
// shapes share the same poolMatchmaker decision core.
//
// Stale-view seat collisions fire the guardrail's capacity rejection
// naturally: instances race for the last seat, the pool seats one and
// returns the loser's player to the matchmaking queue.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/benchmark"
	"github.com/purplepudding/bricks/matchmaking/internal/external"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func main() {
	var (
		players      = flag.Int("players", 400, "total players submitted per pattern")
		arrival      = flag.Duration("arrival", 2*time.Millisecond, "interval between player arrivals")
		rate         = flag.Float64("rate", 0, "arrival rate in players/sec; overrides -arrival when > 0")
		concurrency  = flag.Int("concurrency", 8, "in-flight decisions per matchmaker instance")
		runTimeout   = flag.Duration("run-timeout", 60*time.Second, "cap for each pattern run")
		batchSize    = flag.Int("batch-size", 8, "worker-side batch size for pattern B")
		batchMaxWait = flag.Duration("batch-max-wait", 10*time.Millisecond, "worker-side batch deadline for pattern B")
		delayMin     = flag.Duration("delay-min", 0, "lower bound of the simulated external-service response delay (with -delay-max; 0 disables)")
		delayMax     = flag.Duration("delay-max", 0, "upper bound of the simulated external-service response delay; 0 disables the delay")
		matchSize    = flag.Int("match-size", 12, "party size the worker's guardrail enforces")
		fleetCount   = flag.Int("fleet-instances", 3, "number of independent matchmaker instances (the fleet core) per pattern")
	)
	flag.Parse()

	// -rate (players/sec) is the knob the spike profile scales by; it
	// overrides -arrival when set.
	arrivalInterval := *arrival
	if *rate > 0 {
		arrivalInterval = time.Duration(float64(time.Second) / *rate)
	}

	cfg := benchmark.Config{
		Players:     *players,
		Arrival:     arrivalInterval,
		MatchSize:   int32(*matchSize),
		Concurrency: int32(*concurrency),
		BatchSize:   *batchSize,
		MaxWait:     *batchMaxWait,
		RunTimeout:  *runTimeout,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The service-latency delay is a server-side knob; each instance's
	// reference server is stood up with it.
	delayOpt := external.WithRespondDelay(*delayMin, *delayMax)

	patterns := []struct {
		name    string
		factory instanceFactory
	}{
		{"A1", a1Factory},
		{"A2", a2Factory},
		{"B", bFactory},
		{"C", cFactory},
	}

	fmt.Printf("load profile: %d players @ %.0f players/sec (interval %s), match_size %d, concurrency %d/instance, batch %d/%s, timeout %s, fleet %d instances",
		cfg.Players, 1/cfg.Arrival.Seconds(), cfg.Arrival, cfg.MatchSize, cfg.Concurrency, cfg.BatchSize, cfg.MaxWait, cfg.RunTimeout, *fleetCount)
	if *delayMax > 0 {
		fmt.Printf(", service delay %s-%s", *delayMin, *delayMax)
	}
	fmt.Printf("\n\n")

	for _, p := range patterns {
		result, err := runPattern(ctx, cfg, delayOpt, *fleetCount, p.factory)
		if err != nil {
			slog.Error("pattern run failed", "pattern", p.name, "err", err)
			os.Exit(1)
		}
		printResult(p.name, result)
	}
}

// instanceFactory stands up one fleet instance of a wire pattern: its
// reference service over bufconn, the worker-side decider adapter (the
// interface between the core code and the external service), and the traffic
// counters. The returned cleanup stops the server and closes the connection.
type instanceFactory func(ctx context.Context, cfg benchmark.Config, delay external.ServerOption) (benchmark.FleetInstance, func(), error)

// runPattern stands up the fleet core for one wire pattern: N independent
// matchmaker instances — each the factory's decider adapter talking to its
// own reference-service replica over bufconn — pulling from one shared player
// queue and arbitrating seat claims through one common match pool
// (benchmark.RunFleet).
func runPattern(ctx context.Context, cfg benchmark.Config, delay external.ServerOption, count int, factory instanceFactory) (*benchmark.Result, error) {
	var (
		instances []benchmark.FleetInstance
		cleanups  []func()
	)
	for i := 0; i < count; i++ {
		inst, cleanup, err := factory(ctx, cfg, delay)
		if err != nil {
			for _, c := range cleanups {
				c()
			}
			return nil, err
		}
		instances = append(instances, inst)
		cleanups = append(cleanups, cleanup)
	}
	defer func() {
		for _, c := range cleanups {
			c()
		}
	}()

	return benchmark.RunFleet(ctx, cfg, instances)
}

// serveBufconn starts srv over an in-process bufconn listener and returns a
// client connection dialed into it.
func serveBufconn(ctx context.Context, srv *grpc.Server) (*grpc.ClientConn, error) {
	lis := bufconn.Listen(1024 * 1024)
	go func() {
		_ = srv.Serve(lis)
	}()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// a1Factory stands up one A1 fleet instance: the A1 reference service and the
// worker-side adapter (unary submissions + client-streaming pool sync).
func a1Factory(ctx context.Context, cfg benchmark.Config, delay external.ServerOption) (benchmark.FleetInstance, func(), error) {
	srv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingA1ServiceServer(srv, external.NewA1Server(int(cfg.MatchSize), delay))
	conn, err := serveBufconn(ctx, srv)
	if err != nil {
		return benchmark.FleetInstance{}, nil, err
	}
	decider, err := benchmark.NewA1Decider(ctx, externalv1.NewExternalMatchmakingA1ServiceClient(conn))
	if err != nil {
		_ = conn.Close()
		srv.GracefulStop()
		return benchmark.FleetInstance{}, nil, err
	}
	return benchmark.FleetInstance{Decider: decider, Stats: decider}, func() { _ = conn.Close(); srv.GracefulStop() }, nil
}

// a2Factory stands up one A2 fleet instance: the A2 reference service and the
// stateless worker-side adapter (unary submission with the pool piggybacked).
func a2Factory(ctx context.Context, cfg benchmark.Config, delay external.ServerOption) (benchmark.FleetInstance, func(), error) {
	srv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingA2ServiceServer(srv, external.NewA2Server(int(cfg.MatchSize), delay))
	conn, err := serveBufconn(ctx, srv)
	if err != nil {
		return benchmark.FleetInstance{}, nil, err
	}
	decider := benchmark.NewA2Decider(externalv1.NewExternalMatchmakingA2ServiceClient(conn))
	return benchmark.FleetInstance{Decider: decider, Stats: decider}, func() { _ = conn.Close(); srv.GracefulStop() }, nil
}

// bFactory stands up one B fleet instance: the B reference service and the
// worker-side batcher adapter (batch submission, one pool snapshot per batch).
func bFactory(ctx context.Context, cfg benchmark.Config, delay external.ServerOption) (benchmark.FleetInstance, func(), error) {
	srv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingBServiceServer(srv, external.NewBServer(int(cfg.MatchSize), delay))
	conn, err := serveBufconn(ctx, srv)
	if err != nil {
		return benchmark.FleetInstance{}, nil, err
	}
	decider := benchmark.NewBDecider(externalv1.NewExternalMatchmakingBServiceClient(conn), cfg.BatchSize, cfg.MaxWait)
	return benchmark.FleetInstance{Decider: decider, Stats: decider}, func() { _ = conn.Close(); srv.GracefulStop() }, nil
}

// cFactory stands up one C fleet instance: the C reference service and the
// shared bidi session adapter (pipelined submissions over one session).
func cFactory(ctx context.Context, cfg benchmark.Config, delay external.ServerOption) (benchmark.FleetInstance, func(), error) {
	srv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingCServiceServer(srv, external.NewCServer(int(cfg.MatchSize), delay))
	conn, err := serveBufconn(ctx, srv)
	if err != nil {
		return benchmark.FleetInstance{}, nil, err
	}
	decider, err := benchmark.NewCDecider(ctx, externalv1.NewExternalMatchmakingCServiceClient(conn))
	if err != nil {
		_ = conn.Close()
		srv.GracefulStop()
		return benchmark.FleetInstance{}, nil, err
	}
	return benchmark.FleetInstance{Decider: decider, Stats: decider}, func() { _ = conn.Close(); srv.GracefulStop() }, nil
}

func printResult(pattern string, r *benchmark.Result) {
	fmt.Printf("pattern %s\n", pattern)
	fmt.Printf("  matched:              %d/%d (%.1f%%)\n", r.Matched, r.Players, r.MatchRate*100)
	if r.Stranded > 0 {
		fmt.Printf("  stranded:             %d (seated in incomplete matches)\n", r.Stranded)
	}
	fmt.Printf("  matched/sec:          %.1f\n", r.MatchedPerSec)
	fmt.Printf("  wall time:            %s\n", r.WallTime)
	fmt.Printf("  enqueue->MatchFound:  p50 %s  p95 %s  p99 %s\n", r.LatencyP50, r.LatencyP95, r.LatencyP99)
	fmt.Printf("  time-to-match:        min %s  mean %s  max %s\n", r.LatencyMin, r.LatencyMean, r.LatencyMax)
	fmt.Printf("  requests/player:      %.2f\n", r.RequestsPerPlayer)
	fmt.Printf("  bytes/player:         %.0f\n", r.BytesPerPlayer)
	fmt.Printf("  rejections:           %s (rate %.2f)\n", formatRejections(r.Rejections), r.RejectionRate)
	if r.PoolLagMax > 0 || r.PoolLagAvg > 0 {
		fmt.Printf("  pool version lag:     avg %.2f  max %d\n", r.PoolLagAvg, r.PoolLagMax)
	}
	fmt.Println()
}

func formatRejections(rejections map[string]int64) string {
	if len(rejections) == 0 {
		return "none"
	}
	out := ""
	for _, reason := range []string{"membership", "capacity", "collision", "not_seated"} {
		if n := rejections[reason]; n > 0 {
			if out != "" {
				out += ", "
			}
			out += fmt.Sprintf("%s=%d", reason, n)
		}
	}
	if out == "" {
		return "none"
	}
	return out
}
