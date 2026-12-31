package service

import (
	"log/slog"
	"net"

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

	// Leaver cleanup is queue-scoped: each queue's worker sweeps its own
	// queue with the queue's timeout/patchiness (design D7). The former
	// service-level global cleanup goroutine is gone — with per-queue bus
	// scoping there is no global queue for it to sweep.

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
