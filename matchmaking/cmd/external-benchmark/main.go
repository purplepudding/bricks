// Command external-benchmark runs the external-matchmaking wire-pattern
// benchmark: for each candidate shape (A1, A2, B, C) it serves the reference
// implementation in-process over bufconn, drives the real worker
// (concurrent dispatcher + guardrail) with a fixed player count at a fixed
// arrival rate, and prints the per-pattern metric set.
//
// The benchmark measures the transport pattern, not different matchmakers:
// all four shapes share the same poolMatchmaker decision core. The Fleet
// pattern is the exception by design: N independent matchmaker instances
// (each a real worker + reference-service replica) pull from one shared
// player queue and arbitrate seat claims through one common match pool, so
// stale-view collisions fire the guardrail's capacity rejection naturally.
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
		concurrency  = flag.Int("concurrency", 8, "in-flight decisions per pattern")
		runTimeout   = flag.Duration("run-timeout", 60*time.Second, "cap for each pattern run")
		batchSize    = flag.Int("batch-size", 8, "worker-side batch size for pattern B")
		batchMaxWait = flag.Duration("batch-max-wait", 10*time.Millisecond, "worker-side batch deadline for pattern B")
		delayMin     = flag.Duration("delay-min", 0, "lower bound of the simulated external-service response delay (with -delay-max; 0 disables)")
		delayMax     = flag.Duration("delay-max", 0, "upper bound of the simulated external-service response delay; 0 disables the delay")
		matchSize    = flag.Int("match-size", 12, "party size the worker's guardrail enforces")
		fleetCount   = flag.Int("fleet-instances", 3, "number of independent matchmaker instances for pattern Fleet")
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

	// The service-latency delay is a server-side knob; each pattern's run
	// function threads it into the reference server it stands up.
	delayOpt := external.WithRespondDelay(*delayMin, *delayMax)

	patterns := []struct {
		name string
		run  func(context.Context, benchmark.Config) (*benchmark.Result, error)
	}{
		{"A1", func(ctx context.Context, cfg benchmark.Config) (*benchmark.Result, error) {
			return runA1(ctx, cfg, delayOpt)
		}},
		{"A2", func(ctx context.Context, cfg benchmark.Config) (*benchmark.Result, error) {
			return runA2(ctx, cfg, delayOpt)
		}},
		{"B", func(ctx context.Context, cfg benchmark.Config) (*benchmark.Result, error) {
			return runB(ctx, cfg, delayOpt)
		}},
		{"C", func(ctx context.Context, cfg benchmark.Config) (*benchmark.Result, error) {
			return runC(ctx, cfg, delayOpt)
		}},
		{"Fleet", func(ctx context.Context, cfg benchmark.Config) (*benchmark.Result, error) {
			return runFleet(ctx, cfg, delayOpt, *fleetCount)
		}},
	}

	fmt.Printf("load profile: %d players @ %.0f players/sec (interval %s), match_size %d, concurrency %d, batch %d/%s, timeout %s, fleet %d instances",
		cfg.Players, 1/cfg.Arrival.Seconds(), cfg.Arrival, cfg.MatchSize, cfg.Concurrency, cfg.BatchSize, cfg.MaxWait, cfg.RunTimeout, *fleetCount)
	if *delayMax > 0 {
		fmt.Printf(", service delay %s-%s", *delayMin, *delayMax)
	}
	fmt.Printf("\n\n")

	for _, p := range patterns {
		result, err := p.run(ctx, cfg)
		if err != nil {
			slog.Error("pattern run failed", "pattern", p.name, "err", err)
			os.Exit(1)
		}
		printResult(p.name, result)
	}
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

func runA1(ctx context.Context, cfg benchmark.Config, delay external.ServerOption) (*benchmark.Result, error) {
	srv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingA1ServiceServer(srv, external.NewA1Server(int(cfg.MatchSize), delay))
	conn, err := serveBufconn(ctx, srv)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(); srv.GracefulStop() }()

	decider, err := benchmark.NewA1Decider(ctx, externalv1.NewExternalMatchmakingA1ServiceClient(conn))
	if err != nil {
		return nil, err
	}
	return benchmark.Run(ctx, cfg, decider, decider)
}

func runA2(ctx context.Context, cfg benchmark.Config, delay external.ServerOption) (*benchmark.Result, error) {
	srv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingA2ServiceServer(srv, external.NewA2Server(int(cfg.MatchSize), delay))
	conn, err := serveBufconn(ctx, srv)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(); srv.GracefulStop() }()

	decider := benchmark.NewA2Decider(externalv1.NewExternalMatchmakingA2ServiceClient(conn))
	return benchmark.Run(ctx, cfg, decider, decider)
}

func runB(ctx context.Context, cfg benchmark.Config, delay external.ServerOption) (*benchmark.Result, error) {
	srv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingBServiceServer(srv, external.NewBServer(int(cfg.MatchSize), delay))
	conn, err := serveBufconn(ctx, srv)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(); srv.GracefulStop() }()

	decider := benchmark.NewBDecider(externalv1.NewExternalMatchmakingBServiceClient(conn), cfg.BatchSize, cfg.MaxWait)
	return benchmark.Run(ctx, cfg, decider, decider)
}

func runC(ctx context.Context, cfg benchmark.Config, delay external.ServerOption) (*benchmark.Result, error) {
	srv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingCServiceServer(srv, external.NewCServer(int(cfg.MatchSize), delay))
	conn, err := serveBufconn(ctx, srv)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(); srv.GracefulStop() }()

	decider, err := benchmark.NewCDecider(ctx, externalv1.NewExternalMatchmakingCServiceClient(conn))
	if err != nil {
		return nil, err
	}
	return benchmark.Run(ctx, cfg, decider, decider)
}

// runFleet stands up the fleet: N independent matchmaker instances (each a
// real worker + A2 service replica over bufconn, so each holds its own
// decision core and possibly-stale pool view) pulling from one shared player
// queue and arbitrating seat claims through one common match pool. Stale-view
// seat collisions are the headline signal: instances race for the last seat,
// the pool seats one and returns the loser's player to the matchmaking queue.
func runFleet(ctx context.Context, cfg benchmark.Config, delay external.ServerOption, count int) (*benchmark.Result, error) {
	var (
		instances []benchmark.FleetInstance
		cleanups  []func()
	)
	for i := 0; i < count; i++ {
		srv := grpc.NewServer()
		externalv1.RegisterExternalMatchmakingA2ServiceServer(srv, external.NewA2Server(int(cfg.MatchSize), delay))
		conn, err := serveBufconn(ctx, srv)
		if err != nil {
			return nil, err
		}
		decider := benchmark.NewA2Decider(externalv1.NewExternalMatchmakingA2ServiceClient(conn))
		instances = append(instances, benchmark.FleetInstance{Decider: decider, Stats: decider})
		cleanups = append(cleanups, func() { _ = conn.Close(); srv.GracefulStop() })
	}
	defer func() {
		for _, c := range cleanups {
			c()
		}
	}()

	return benchmark.RunFleet(ctx, cfg, instances)
}

func printResult(pattern string, r *benchmark.Result) {
	fmt.Printf("pattern %s\n", pattern)
	fmt.Printf("  matched:              %d/%d (%.1f%%)\n", r.Matched, r.Players, r.MatchRate*100)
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
