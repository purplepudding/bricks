package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/purplepudding/bricks/lib/clients/natscli"
	"github.com/purplepudding/bricks/lib/config"
	matchmakingcfg "github.com/purplepudding/bricks/matchmaking/config"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/worker"
)

func main() {
	// Load config from embedded defaults
	var cfg matchmakingcfg.Config
	if err := config.Load("matchmaking", matchmakingcfg.DefaultCfg, &cfg); err != nil {
		slog.Error("failed to load config", "err", err)
		return
	}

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
		QueueSize:        cfg.QueueSize,
		MatchSize:        cfg.MatchSize,
		Concurrency:      cfg.WorkerConcurrency,
		NATSURL:          cfg.NATS.URL,
		LeaverTimeout:    leaverTimeout,
		LeaverPatchiness: leaverPatchiness,
	}

	// Wire the match decider seam. An empty external address disables the
	// seam: the worker runs the local match-resolution strategy and never
	// calls an external service.
	decider, err := worker.NewDecider(cfg.ExternalAddr)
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
