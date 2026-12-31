package service

import (
	"context"
	"log/slog"
	"net"

	matchmakingv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/lib/clients/natscli"
	"github.com/purplepudding/bricks/lib/clients/settingscli"
	"github.com/purplepudding/bricks/lib/clients/valkeycli"
	"github.com/purplepudding/bricks/lib/microservice"
	"github.com/purplepudding/bricks/matchmaking/config"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/grpcsvc"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/purplepudding/bricks/matchmaking/internal/store"
	"google.golang.org/grpc"
)

// settingsAddr is the settings service address. The config loader reads the
// same address one-shot at boot; the registry source watches it live for the
// queue registry (design D1). Externalising the address is tracked by the
// config loader's TODO.
const settingsAddr = "settings:8080"

// settingsServiceName is the name this service's settings are filed under —
// the same name the config loader reads.
const settingsServiceName = "matchmaking"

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

	// The live queue registry: the settings client's watch converges a source
	// on it (designs D1/D5/D6). The client dials lazily, so wiring never fails
	// on an unreachable settings service — the source retries with backoff and
	// the registry stays empty until a valid registry is applied, leaving
	// enrollment on the default queue and named-queue enrollment rejected.
	settingsCli, err := settingscli.New(settingscli.Config{Addr: settingsAddr})
	if err != nil {
		return err
	}
	live := registry.NewLive()
	source := registry.NewSource(registry.NewClientReader(settingsCli, settingsServiceName), live)
	go func() {
		if err := source.Run(context.Background()); err != nil && err != context.Canceled {
			slog.Error("registry source stopped", "err", err)
		}
	}()

	service.server = microservice.GRPCServer(cfg, func(g *grpc.Server) {
		matchmakingv1.RegisterMatchmakingServiceServer(g, grpcsvc.NewMatchmakingService(matchmaker, bus, live))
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
