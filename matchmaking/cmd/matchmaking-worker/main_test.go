package main

import (
	"testing"

	"github.com/purplepudding/bricks/lib/config"
	matchmakingcfg "github.com/purplepudding/bricks/matchmaking/config"
	"go.opentelemetry.io/otel"
)

// TestSetupObservabilityDisabled verifies that with export disabled,
// setupObservability installs nothing globally and its shutdown is a safe
// no-op: the instrumentation paths must cost nothing in this mode.
func TestSetupObservabilityDisabled(t *testing.T) {
	var cfg matchmakingcfg.Config
	if err := config.Load("matchmaking", matchmakingcfg.DefaultCfg, &cfg); err != nil {
		t.Fatalf("load config: %v", err)
	}
	cfg.ObservabilityEnabled = false

	before := otel.GetTracerProvider()
	shutdown, err := setupObservability(cfg)
	if err != nil {
		t.Fatalf("setupObservability with export disabled: %v", err)
	}
	if got := otel.GetTracerProvider(); got != before {
		t.Error("disabled export installed a tracer provider")
	}
	shutdown() // must be a safe no-op
}

// TestSetupObservabilityEnabled verifies that with export enabled,
// setupObservability installs the tracer and meter providers globally and
// its shutdown closes them. Exporter selection is pinned to "none" so the
// test does not depend on a collector being reachable.
func TestSetupObservabilityEnabled(t *testing.T) {
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")

	var cfg matchmakingcfg.Config
	if err := config.Load("matchmaking", matchmakingcfg.DefaultCfg, &cfg); err != nil {
		t.Fatalf("load config: %v", err)
	}
	cfg.ObservabilityEnabled = true

	beforeTracer := otel.GetTracerProvider()
	beforeMeter := otel.GetMeterProvider()
	shutdown, err := setupObservability(cfg)
	if err != nil {
		t.Fatalf("setupObservability with export enabled: %v", err)
	}
	if got := otel.GetTracerProvider(); got == beforeTracer {
		t.Error("enabled export did not install a tracer provider")
	}
	if got := otel.GetMeterProvider(); got == beforeMeter {
		t.Error("enabled export did not install a meter provider")
	}
	shutdown() // must not panic
}

// TestObservabilityEnvOverride verifies the BRICKS_ environment override
// flips the config's observability flag in both directions.
func TestObservabilityEnvOverride(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		t.Setenv("BRICKS_OBSERVABILITYENABLED", "false")
		var cfg matchmakingcfg.Config
		if err := config.Load("matchmaking", matchmakingcfg.DefaultCfg, &cfg); err != nil {
			t.Fatalf("load config: %v", err)
		}
		if cfg.EnableObservability() {
			t.Error("BRICKS_OBSERVABILITYENABLED=false did not disable export")
		}
	})

	t.Run("enabled", func(t *testing.T) {
		t.Setenv("BRICKS_OBSERVABILITYENABLED", "true")
		var cfg matchmakingcfg.Config
		if err := config.Load("matchmaking", matchmakingcfg.DefaultCfg, &cfg); err != nil {
			t.Fatalf("load config: %v", err)
		}
		if !cfg.EnableObservability() {
			t.Error("BRICKS_OBSERVABILITYENABLED=true did not enable export")
		}
	})
}
