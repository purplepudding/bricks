package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/purplepudding/bricks"
	"github.com/purplepudding/bricks/lib/clients/natscli"
	"github.com/purplepudding/bricks/lib/config"
	"github.com/purplepudding/bricks/lib/observability"
	matchmakingcfg "github.com/purplepudding/bricks/matchmaking/config"
	"github.com/purplepudding/bricks/matchmaking/internal/allocator"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"go.opentelemetry.io/otel"
)

func main() {
	// Load config from embedded defaults
	var cfg matchmakingcfg.Config
	if err := config.Load("matchmaking", matchmakingcfg.DefaultCfg, &cfg); err != nil {
		slog.Error("failed to load config", "err", err)
		return
	}

	// No allocator address configured: allocation is disabled (design D6).
	// The matchmaking worker publishes completed matches directly and there
	// is nothing for this worker to do — exit without starting.
	if cfg.AllocatorAddr == "" {
		slog.Info("no allocator_addr configured; allocation is disabled, allocator worker not started")
		return
	}

	// OTel export, gated by configuration and following the lib/microservice
	// launcher pattern: when enabled, the tracer and meter providers are
	// installed globally — the allocator worker and the instrumented external
	// dial pick them up; when disabled, the global no-op providers keep every
	// instrumentation path free.
	shutdown, err := setupObservability(cfg)
	if err != nil {
		slog.Error("failed to enable observability export", "err", err)
		return
	}
	defer shutdown()

	// Create NATS bus
	natsCfg := natscli.Config{URL: cfg.NATS.URL}
	js, err := natscli.NewJetStream(natsCfg)
	if err != nil {
		slog.Error("failed to create NATS JetStream", "err", err)
		return
	}
	bus := core.NewNATSBus(js)

	// Dial the external allocator. An empty address is unreachable here (it
	// exited above); a configured address dials lazily.
	alloc, err := allocator.NewAllocator(cfg.AllocatorAddr)
	if err != nil {
		slog.Error("failed to create server allocator", "err", err)
		return
	}

	// Create worker. TODO(multi-queue): the supervisor runs one allocation
	// loop per registry queue and this binary is retired (design D5); until
	// it lands, this worker serves the default queue (design D10).
	w := allocator.NewAllocatorWorker(bus, alloc, allocator.AllocatorWorkerConfig{
		Concurrency: cfg.AllocatorConcurrency,
		QueueID:     registry.DefaultQueueID,
	})

	slog.Info("starting allocator worker", "allocator", cfg.AllocatorAddr)

	// Run the worker
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := w.Run(ctx); err != nil {
		slog.Error("allocator worker exited", "err", err)
	}
}

// setupObservability installs the OTel tracer and meter providers when the
// configuration enables export, following the lib/microservice launcher
// pattern, and returns a shutdown function for them. When export is disabled
// nothing is installed and the returned shutdown is a no-op: the
// instrumentation code paths run unconditionally and cost nothing.
func setupObservability(cfg matchmakingcfg.Config) (func(), error) {
	if !cfg.EnableObservability() {
		return func() {}, nil
	}
	tp, mp, err := observability.EnableExport("matchmaking-allocator", bricks.Version)
	if err != nil {
		return nil, fmt.Errorf("enable observability export: %w", err)
	}
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	return func() {
		_ = tp.Shutdown(context.Background())
		_ = mp.Shutdown(context.Background())
	}, nil
}
