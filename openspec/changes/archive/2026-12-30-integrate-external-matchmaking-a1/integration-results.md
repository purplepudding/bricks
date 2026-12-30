# Integration suite run — external seam exercised (task 6.2)

`mage integrationTest matchmaking` (= `go test ./matchmaking/... -run Integration`)
was run against a live local stack with the external decider seam ENABLED.
All three integration tests pass.

## Infrastructure

- NATS with JetStream: `docker run -d -p 4222:4222 nats:latest -js -sd /tmp/nats-js`
  (the image's baked-in config does not enable JetStream; the worker/service
  require a JetStream context).
- Valkey: `docker run -d -p 6379:6379 valkey/valkey:latest`
  (the default config's valkey address is the k8s service name
  `matchmaking-valkey:6379`; the harness overrides it to `127.0.0.1:6379`).

## Harness

The suite dials `localhost:8080` (the standalone matchmaking service's default
address), and the seam needs `external_addr` set — which the koanf env
override cannot reach (`BRICKS_EXTERNAL_ADDR` maps to key `external.addr`,
not the `external_addr` tag). So verification used a throwaway harness
binary (deleted after the run) that wires, in one process:

1. the player-facing `matchmaking/service.Service` on `:8080` (shipped wire
   path: valkey store + NATS bus + grpcsvc + leaver cleanup),
2. the worker with the external decider (`worker.NewDecider(cfg.ExternalAddr)`,
   same wiring as `matchmaking/cmd/matchmaking-worker`; the harness exits if
   the constructed decider is the `LocalStubDecider`, proving the seam is on),
3. the reference external server (`external.NewA1Server`) on a local port —
   the worker dials it exactly as it would a third-party service.

Config overrides the harness applies: `match_size = 1` and valkey at
`127.0.0.1:6379`. `match_size = 1` is required for the suite to stay valid
with the seam on: external proposals are *tracked* matches (non-empty match
id) that publish only when the merged roster reaches the configured match
size, and `TestIntegration_RequestMatch_EnrollAwaitAndReceive` enrolls a
single player. With match size 1 every acceptance completes its match
immediately, so each decision still goes out over `SubmitPlayer` and the pool
propagates over `SyncPool` — the seam is fully exercised — while the
single-player enrollment flow still receives `MatchFound`.

Harness source (for reproduction; not shipped):

```go
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/lib/clients/natscli"
	"github.com/purplepudding/bricks/lib/config"
	matchmakingcfg "github.com/purplepudding/bricks/matchmaking/config"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/external"
	"github.com/purplepudding/bricks/matchmaking/internal/worker"
	"github.com/purplepudding/bricks/matchmaking/service"
	"google.golang.org/grpc"
)

func main() {
	var cfg matchmakingcfg.Config
	if err := config.Load("matchmaking", matchmakingcfg.DefaultCfg, &cfg); err != nil {
		slog.Error("failed to load config", "err", err)
		os.Exit(1)
	}

	cfg.Valkey.Addr = "127.0.0.1:6379"
	cfg.MatchSize = 1

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		slog.Error("listen for external reference server", "err", err)
		os.Exit(1)
	}
	extSrv := grpc.NewServer()
	externalv1.RegisterExternalMatchmakingSyncedPoolServiceServer(extSrv, external.NewA1Server(int(cfg.MatchSize)))
	go func() {
		if err := extSrv.Serve(lis); err != nil {
			slog.Error("external reference server", "err", err)
			os.Exit(1)
		}
	}()
	cfg.ExternalAddr = lis.Addr().String()
	slog.Info("external reference server listening", "addr", cfg.ExternalAddr)

	js, err := natscli.NewJetStream(natscli.Config{URL: cfg.NATS.URL})
	if err != nil {
		slog.Error("failed to create NATS JetStream", "err", err)
		os.Exit(1)
	}
	bus := core.NewNATSBus(js)

	leaverTimeout, err := time.ParseDuration(cfg.LeaverTimeout)
	if err != nil {
		slog.Error("invalid leaver_timeout", "err", err)
		os.Exit(1)
	}
	leaverPatchiness, err := time.ParseDuration(cfg.LeaverPatchiness)
	if err != nil {
		slog.Error("invalid leaver_patchiness", "err", err)
		os.Exit(1)
	}
	wcfg := worker.WorkerConfig{
		QueueSize:        cfg.QueueSize,
		MatchSize:        cfg.MatchSize,
		Concurrency:      cfg.WorkerConcurrency,
		NATSURL:          cfg.NATS.URL,
		LeaverTimeout:    leaverTimeout,
		LeaverPatchiness: leaverPatchiness,
	}

	decider, err := worker.NewDecider(cfg.ExternalAddr)
	if err != nil {
		slog.Error("failed to create match decider", "err", err)
		os.Exit(1)
	}
	if _, ok := decider.(worker.LocalStubDecider); ok {
		slog.Error("seam disabled: local strategy selected despite external address", "addr", cfg.ExternalAddr)
		os.Exit(1)
	}

	w := worker.NewWorker(bus, decider, wcfg)

	svc := &service.Service{}
	if err := svc.Wire(&cfg); err != nil {
		slog.Error("failed to wire matchmaking service", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		slog.Info("starting matchmaking service", "addr", cfg.ServingAddr)
		if err := svc.Run(); err != nil {
			slog.Error("matchmaking service exited", "err", err)
			os.Exit(1)
		}
	}()

	go func() {
		slog.Info("starting matchmaking worker with external seam", "external_addr", cfg.ExternalAddr)
		if err := w.Run(ctx); err != nil {
			slog.Error("worker exited", "err", err)
			os.Exit(1)
		}
	}()

	fmt.Println("READY")

	<-ctx.Done()
	slog.Info("shutting down")
}
```

## Results

```
=== RUN   TestIntegration_RequestMatch_EnrollAwaitAndReceive
--- PASS: TestIntegration_RequestMatch_EnrollAwaitAndReceive (0.01s)
=== RUN   TestIntegration_RequestMatch_PlayerIDValidation
=== RUN   TestIntegration_RequestMatch_PlayerIDValidation/missing_authorization_header
=== RUN   TestIntegration_RequestMatch_PlayerIDValidation/malformed_bearer_token
=== RUN   TestIntegration_RequestMatch_PlayerIDValidation/token_without_player_id_claim
=== RUN   TestIntegration_RequestMatch_PlayerIDValidation/token_signed_with_wrong_secret
--- PASS: TestIntegration_RequestMatch_PlayerIDValidation (0.02s)
=== RUN   TestIntegration_RequestMatch_ConcurrentEnrollment
--- PASS: TestIntegration_RequestMatch_ConcurrentEnrollment (0.01s)
PASS
ok  	github.com/purplepudding/bricks/matchmaking/internal/test	0.044s
```

Seam-exercised evidence beyond the type guard: the decider opens its
`SyncPool` stream at construction and fails worker startup if it cannot
(the harness started cleanly), every decision went through `SubmitPlayer`
against the reference server, and each acceptance advanced the pool version
that propagated over the stream. No rejections, drops, or errors logged.

Note: the harness log carries one pre-existing line —
`error loading configuration from settings service - continuing` from
`lib/config/loader.go` (the settings service is not running locally; the
loader continues). Unrelated to this change.
