package config

import (
	_ "embed"

	"github.com/purplepudding/bricks/lib/clients/natscli"
	"github.com/purplepudding/bricks/lib/clients/valkeycli"
	"github.com/purplepudding/bricks/lib/config"
)

//go:embed defaults.yaml
var DefaultCfg []byte

// Config carries only the shared infrastructure knobs — serving, Valkey,
// NATS, and observability (design D12). Everything queue-shaped — teams, the
// external matchmaking and allocator endpoints, retry caps, leaver and
// concurrency knobs — lives in the settings service's queue registry and is
// applied per queue by the supervisor; environment overrides for the removed
// knobs no longer apply.
type Config struct {
	config.Microservice `koanf:",squash"`
	Valkey              valkeycli.Config `koanf:"valkey"`
	NATS                natscli.Config   `koanf:"nats"`
}
