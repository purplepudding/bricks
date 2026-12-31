package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/purplepudding/bricks"
	"github.com/purplepudding/bricks/lib/clients/natscli"
	"github.com/purplepudding/bricks/lib/clients/settingscli"
	"github.com/purplepudding/bricks/lib/config"
	"github.com/purplepudding/bricks/lib/observability"
	matchmakingcfg "github.com/purplepudding/bricks/matchmaking/config"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/purplepudding/bricks/matchmaking/internal/supervisor"
	"go.opentelemetry.io/otel"
)

// settingsAddr is the settings service address — the same address the config
// loader and the matchmaking service read (design D1). The supervisor's
// registry source watches it live for the queue registry; externalising the
// address is tracked by the config loader's TODO.
const settingsAddr = "settings:8080"

// settingsServiceName is the name this service's settings are filed under —
// the same name the config loader reads.
const settingsServiceName = "matchmaking"

func main() {
	// Load config from embedded defaults. Only infrastructure knobs remain
	// the process's responsibility — serving/NATS/Valkey addresses,
	// observability: everything queue-shaped lives in the settings registry
	// (designs D5/D12).
	var cfg matchmakingcfg.Config
	if err := config.Load("matchmaking", matchmakingcfg.DefaultCfg, &cfg); err != nil {
		slog.Error("failed to load config", "err", err)
		return
	}

	// OTel export, gated by configuration and following the lib/microservice
	// launcher pattern: when enabled, the tracer and meter providers are
	// installed globally — the per-queue workers, their deciders, the
	// allocation loops, and the instrumented external dials all pick them up;
	// when disabled, the global no-op providers keep every instrumentation
	// path free.
	shutdown, err := setupObservability(cfg)
	if err != nil {
		slog.Error("failed to enable observability export", "err", err)
		return
	}
	defer shutdown()

	// Create NATS bus: the queues, their players, and the match results all
	// flow over it, scoped per queue (design D7).
	natsCfg := natscli.Config{URL: cfg.NATS.URL}
	js, err := natscli.NewJetStream(natsCfg)
	if err != nil {
		slog.Error("failed to create NATS JetStream", "err", err)
		return
	}
	bus := core.NewNATSBus(js)

	// The queue registry: the settings client's watch converges a source on
	// it (designs D1/D5/D6). The client dials lazily, so wiring never fails
	// on an unreachable settings service — the source retries with backoff,
	// and the registry stays empty (zero queues) until a valid registry is
	// applied: the supervisor runs no queues rather than a silent fallback.
	settingsCli, err := settingscli.New(settingscli.Config{Addr: settingsAddr})
	if err != nil {
		slog.Error("failed to create settings client", "err", err)
		return
	}
	live := registry.NewLive()
	source := registry.NewSource(registry.NewClientReader(settingsCli, settingsServiceName), live)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		if err := source.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("registry source stopped", "err", err)
		}
	}()

	// The supervisor: one match worker and one allocation loop per registry
	// queue, started when a queue is added to the registry and stopped when
	// it is removed (design D5). The queue's own configuration — teams,
	// endpoints, retry caps, leaver knobs, concurrency — comes from the
	// registry, not from this process's static config.
	sup := supervisor.New(bus, live)

	slog.Info("starting matchmaking supervisor")

	if err := sup.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("supervisor exited", "err", err)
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
