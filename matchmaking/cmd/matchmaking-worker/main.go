package main

import (
	"context"
	"log/slog"
	"time"

	matchmakingv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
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
	wcfg := worker.WorkerConfig{
		QueueSize:        100,
		MatchSize:        2,
		Concurrency:      1,
		NATSURL:          cfg.NATS.URL,
		LeaverTimeout:    30 * time.Second,
		LeaverPatchiness: 5 * time.Second,
	}

	// Create worker with match strategy implementation
	w := worker.NewWorker(bus, func(ctx context.Context, playerID string) (*matchmakingv1.Match, error) {
		// TODO: implement actual match resolution (existing match or new match + server)
		return &matchmakingv1.Match{}, nil
	}, wcfg)

	slog.Info("starting matchmaking worker")

	// Run the worker
	ctx, cancel := context.WithTimeout(context.Background(), 0*time.Second) // Never timeout for worker
	defer cancel()

	if err := w.Run(ctx); err != nil {
		slog.Error("worker exited", "err", err)
	}
}
