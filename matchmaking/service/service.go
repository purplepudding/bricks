package service

import (
	"context"
	"log/slog"
	"net"
	"time"

	matchmakingv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/lib/clients/natscli"
	"github.com/purplepudding/bricks/lib/clients/valkeycli"
	"github.com/purplepudding/bricks/lib/microservice"
	"github.com/purplepudding/bricks/matchmaking/config"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/grpcsvc"
	"github.com/purplepudding/bricks/matchmaking/internal/store"
	"google.golang.org/grpc"
)

var _ microservice.Service[*config.Config] = (*Service)(nil)

type Service struct {
	server *grpc.Server
	cfg    *config.Config
}

func (service *Service) Wire(cfg *config.Config) error {
	service.cfg = cfg

	valkeyCli := valkeycli.New(cfg.Valkey)

	valkeyStore := store.NewValkeyStore(valkeyCli)

	natsCfg := natscli.Config{URL: cfg.NATS.URL}
	js, err := natscli.NewJetStream(natsCfg)
	if err != nil {
		return err
	}

	bus := core.NewNATSBus(js)

	matchmaker := core.NewMatchmaker(valkeyStore, bus)

	service.server = microservice.GRPCServer(cfg, func(g *grpc.Server) {
		matchmakingv1.RegisterMatchmakingServiceServer(g, grpcsvc.NewMatchmakingService(matchmaker, bus))
	})

	// Start leaver cleanup goroutine: remove waiting players whose stream has been open longer than leaver_timeout.
	leaverTimeout := parseDuration(cfg.LeaverTimeout, 30*time.Second)
	patchiness := parseDuration(cfg.LeaverPatchiness, 5*time.Second)
	if patchiness <= 0 {
		patchiness = 5 * time.Second
	}
	slog.Info("leaver cleanup configured", "timeout", leaverTimeout, "patchiness", patchiness)
	go service.startLeaverCleanup(context.Background(), bus, leaverTimeout, patchiness)

	return nil
}

func (service *Service) Run() error {
	slog.Info("starting service", "svc", "matchmaking", "addr", service.cfg.ServingAddr)

	lis, err := net.Listen("tcp", service.cfg.ServingAddr)
	if err != nil {
		return err
	}

	if err := service.server.Serve(lis); err != nil {
		return err
	}

	return nil
}

// startLeaverCleanup periodically checks the queue for players who have been waiting longer than
// leaverTimeout and removes them from the bus (leaver cleanup on timeout). The queue holds the
// players' records, so it is the source of truth for who is waiting.
func (service *Service) startLeaverCleanup(ctx context.Context, bus core.MatchmakingBus, leaverTimeout time.Duration, patchiness time.Duration) {
	ticker := time.NewTicker(patchiness)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			players, err := bus.ListQueuedPlayers(ctx)
			if err != nil {
				slog.Error("leaver cleanup: failed to list queued players", "error", err)
				continue
			}

			now := time.Now()
			for _, player := range players {
				if now.Sub(player.CreatedAt) > leaverTimeout {
					// Remove this player as a leaver (stream closed or timeout elapsed).
					_ = bus.RemovePlayer(ctx, player.ID)
					slog.Info("leaver cleanup: removed waiting player", "player_id", player.ID, "waited", now.Sub(player.CreatedAt))
				}
			}
		}
	}
}

// parseDuration parses a duration string (e.g. "30s", "5s") and falls back to default on error.
func parseDuration(s string, defaultVal time.Duration) time.Duration {
	if s == "" {
		return defaultVal
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return defaultVal
	}
	return d
}
