package config

import (
	_ "embed"

	"github.com/purplepudding/bricks/lib/clients/natscli"
	"github.com/purplepudding/bricks/lib/clients/valkeycli"
	"github.com/purplepudding/bricks/lib/config"
)

//go:embed defaults.yaml
var DefaultCfg []byte

type Config struct {
	config.Microservice `koanf:",squash"`
	Valkey              valkeycli.Config `koanf:"valkey"`
	NATS                natscli.Config   `koanf:"nats"`
	QueueSize           int32            `koanf:"queue_size"`
	MatchSize           int32            `koanf:"match_size"`
	WorkerConcurrency   int32            `koanf:"worker_concurrency"`
	LeaverTimeout       string           `koanf:"leaver_timeout"`
	LeaverPatchiness    string           `koanf:"leaver_patchiness"`
}
