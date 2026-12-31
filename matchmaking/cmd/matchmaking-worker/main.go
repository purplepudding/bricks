package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/purplepudding/bricks"
	"github.com/purplepudding/bricks/lib/clients/natscli"
	"github.com/purplepudding/bricks/lib/config"
	"github.com/purplepudding/bricks/lib/observability"
	matchmakingcfg "github.com/purplepudding/bricks/matchmaking/config"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/purplepudding/bricks/matchmaking/internal/worker"
	"go.opentelemetry.io/otel"
)

func main() {
	// Load config from embedded defaults
	var cfg matchmakingcfg.Config
	if err := config.Load("matchmaking", matchmakingcfg.DefaultCfg, &cfg); err != nil {
		slog.Error("failed to load config", "err", err)
		return
	}

	// OTel export, gated by configuration and following the lib/microservice
	// launcher pattern: when enabled, the tracer and meter providers are
	// installed globally — the worker, the decider, and the instrumented
	// external dial all pick them up; when disabled, the global no-op
	// providers keep every instrumentation path free.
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

	// Create worker config
	leaverTimeout, err := time.ParseDuration(cfg.LeaverTimeout)
	if err != nil {
		slog.Error("invalid leaver_timeout", "err", err)
		return
	}
	leaverPatchiness, err := time.ParseDuration(cfg.LeaverPatchiness)
	if err != nil {
		slog.Error("invalid leaver_patchiness", "err", err)
		return
	}
	wcfg := worker.WorkerConfig{
		MatchSize:        cfg.MatchSize,
		Concurrency:      cfg.WorkerConcurrency,
		LeaverTimeout:    leaverTimeout,
		LeaverPatchiness: leaverPatchiness,
		// Empty disables allocation (design D6): completed matches publish
		// directly. The allocator worker runs separately and consumes the
		// allocation queue.
		AllocatorAddr: cfg.AllocatorAddr,
		// TODO(multi-queue): the supervisor constructs one worker per
		// registry queue; until it lands, this binary serves the default
		// queue (design D10).
		QueueID: registry.DefaultQueueID,
	}

	// Wire the match decider seam. An empty external address disables the
	// seam: the worker runs the local match-resolution strategy and never
	// calls an external service.
	// TODO(multi-queue): the supervisor constructs one worker per registry
	// queue and builds the decider on the queue's team configuration; until
	// it lands, this binary serves the default queue without teams — solo
	// matches publish unlabelled, exactly as before (design D10). The queue
	// identifier attributes the decider's external-call failure metrics to
	// the queue it serves.
	decider, err := worker.NewDecider(cfg.ExternalAddr, nil, registry.DefaultQueueID)
	if err != nil {
		slog.Error("failed to create match decider", "err", err)
		return
	}

	// Create worker
	w := worker.NewWorker(bus, decider, wcfg)

	slog.Info("starting matchmaking worker")

	// Run the worker
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := w.Run(ctx); err != nil {
		slog.Error("worker exited", "err", err)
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
	tp, mp, err := observability.EnableExport("matchmaking-worker", bricks.Version)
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
