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
	// ExternalAddr is the address of the external matchmaking service the
	// worker submits players to through the decider seam. Empty means the
	// seam is disabled and only the local strategy runs.
	ExternalAddr string `koanf:"external_addr"`
	// AllocatorAddr is the address of the external server allocation service
	// completed matches are allocated through. Empty means allocation is
	// disabled: matches publish without a server and the allocator worker
	// is not started.
	AllocatorAddr string `koanf:"allocator_addr"`
	// AllocatorConcurrency bounds the allocation calls the allocator worker
	// keeps in flight; zero or negative selects the default (1).
	AllocatorConcurrency int32 `koanf:"allocator_concurrency"`
}
