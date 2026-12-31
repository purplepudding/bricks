// Command seed-queues seeds the matchmaking queue registry into the settings
// service: the `default` queue configured to mirror the pre-change static
// behavior (design D10), so clients that send no queue id keep matching
// after a deploy. Seeding is a deployment prerequisite — the registry never
// synthesizes a queue, and an unseeded settings service leaves the supervisor
// running zero queues.
//
// The write is idempotent: the settings store is merge-only and the seed
// carries a single key, so re-running replaces the same value and preserves
// every other setting. Point it at the settings service's address — the
// in-cluster DNS name by default, or a port-forward from a workstation:
//
//	go run ./matchmaking/cmd/seed-queues -addr settings:8080
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	settingsv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/settings"
	"github.com/purplepudding/bricks/lib/clients/settingscli"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
)

// settingsServiceName is the name the matchmaking settings are filed under —
// the same name the matchmaking service and supervisor read (design D1).
const settingsServiceName = "matchmaking"

// defaultAddr is the settings service's in-cluster address — the same
// address the service and supervisor hardcode. Override it to seed from a
// workstation (e.g. a port-forward's localhost endpoint).
const defaultAddr = "settings:8080"

func main() {
	if err := run(); err != nil {
		slog.Error("queue registry seeding failed", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", defaultAddr, "settings service address")
	timeout := flag.Duration("timeout", 10*time.Second, "overall operation timeout")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	cli, err := settingscli.New(settingscli.Config{Addr: *addr})
	if err != nil {
		return fmt.Errorf("create settings client: %w", err)
	}

	return seed(ctx, cli)
}

// seed writes the seeded registry and verifies it landed: the read-back
// settings parse into a registry carrying the default queue, so the
// supervisor will converge on it.
func seed(ctx context.Context, cli *settingscli.Client) error {
	// Write the seed: one atomic write replaces the `queues` key with the
	// seeded registry (design D1); every other setting is preserved by the
	// merge-only store.
	if _, err := cli.ServiceSettingsClient.SetServiceSettings(ctx, &settingsv1.SetServiceSettingsRequest{
		Service:  settingsServiceName,
		Settings: registry.SeedSnapshot(),
	}); err != nil {
		return fmt.Errorf("write queue registry: %w", err)
	}

	// Read it back and confirm the registry parses and carries the default
	// queue.
	resp, err := cli.ServiceSettingsClient.GetServiceSettings(ctx, &settingsv1.GetServiceSettingsRequest{
		Service: settingsServiceName,
	})
	if err != nil {
		return fmt.Errorf("read back settings: %w", err)
	}

	live, err := registry.ParseRegistry(resp.GetSettings())
	if err != nil {
		return fmt.Errorf("read-back registry invalid: %w", err)
	}
	if !live.Has(registry.DefaultQueueID) {
		return fmt.Errorf("read-back registry has no %q queue", registry.DefaultQueueID)
	}

	slog.Info("queue registry seeded",
		"service", settingsServiceName,
		"queues", live.Len(),
		"default_queue", registry.DefaultQueueID)

	return nil
}
