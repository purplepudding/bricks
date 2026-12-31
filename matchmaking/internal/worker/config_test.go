package worker

import (
	"context"
	"testing"
	"time"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestWorkerConfigFromQueue verifies the worker configuration is built from
// the queue's registry configuration (design D11): the player retry cap,
// leaver timeout/patchiness, and worker concurrency become the worker's
// knobs, and match size derives from the team composition (design D8).
func TestWorkerConfigFromQueue(t *testing.T) {
	queue := registry.Queue{
		QueueID:                 "arena",
		Teams:                   []registry.Team{{Label: "red", Size: 2}, {Label: "blue", Size: 3}},
		ExternalMatchmakingAddr: "external.internal:8080",
		AllocatorAddr:           "allocator.internal:8080",
		PlayerRetryCap:          7,
		LeaverTimeout:           45 * time.Second,
		LeaverPatchiness:        10 * time.Second,
		WorkerConcurrency:       4,
	}

	cfg := WorkerConfigFromQueue(queue)

	assert.Equal(t, "arena", cfg.QueueID)
	assert.Equal(t, int32(5), cfg.MatchSize, "match size is the sum of the team sizes")
	assert.Equal(t, int32(4), cfg.Concurrency, "the queue's worker concurrency")
	assert.Equal(t, int32(7), cfg.MaxRetries, "the queue's player retry cap")
	assert.Equal(t, 45*time.Second, cfg.LeaverTimeout, "the queue's leaver timeout")
	assert.Equal(t, 10*time.Second, cfg.LeaverPatchiness, "the queue's leaver patchiness")
	assert.Equal(t, "allocator.internal:8080", cfg.AllocatorAddr, "the queue's allocator address gates allocation")
}

// TestWorkerConfigFromQueueDefaults verifies a queue whose knobs are left
// unset carries the registry's parse-time defaults into the worker config:
// the worker applies exactly the queue's configuration, no more and no less.
func TestWorkerConfigFromQueueDefaults(t *testing.T) {
	settings := map[string]*structpb.Value{
		registry.SettingsKey: mustValue(t, []any{
			map[string]any{
				registry.FieldQueueID: "arena",
				registry.FieldTeams: []any{
					map[string]any{registry.FieldTeamLabel: "solo", registry.FieldTeamSize: float64(4)},
				},
			},
		}),
	}

	parsed, err := registry.ParseRegistry(settings)
	require.NoError(t, err)

	cfg := WorkerConfigFromQueue(parsed.Queues()[0])

	assert.Equal(t, "arena", cfg.QueueID)
	assert.Equal(t, int32(4), cfg.MatchSize)
	assert.Equal(t, int32(registry.DefaultConcurrency), cfg.Concurrency)
	assert.Equal(t, int32(registry.DefaultPlayerRetryCap), cfg.MaxRetries)
	assert.Equal(t, registry.DefaultLeaverTimeout, cfg.LeaverTimeout)
	assert.Equal(t, registry.DefaultLeaverPatchiness, cfg.LeaverPatchiness)
	assert.Empty(t, cfg.AllocatorAddr, "allocation disabled when the queue sets no allocator address")
}

// TestWorker_LeaverSweepUsesQueueTimeout verifies the worker's leaver sweep
// runs against its queue's own knobs (design D7/D11): a player that has
// waited longer than the queue's leaver timeout is removed, while a younger
// player is left alone. The sweep is the queue-scoped counterpart of the
// former service-level cleanup goroutine.
func TestWorker_LeaverSweepUsesQueueTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	now := time.Now()
	bus := &fakeBus{
		players:   make(chan core.Player),
		published: make(chan core.Match, 1),
		queuedPlayers: []core.Player{
			{ID: "leaver", State: core.PlayerWaiting, CreatedAt: now.Add(-35 * time.Second)},
			{ID: "waiter", State: core.PlayerWaiting, CreatedAt: now},
		},
	}

	// No player is ever dequeued (the queue channel stays empty), so the
	// decision loop blocks; the leaver sweep is the only active path.
	w := NewWorker(bus, deciderFunc(func(_ context.Context, _ core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
		return nil, assert.AnError
	}), WorkerConfig{
		QueueID:          "arena",
		MatchSize:        2,
		Concurrency:      1,
		LeaverTimeout:    30 * time.Second,
		LeaverPatchiness: 5 * time.Millisecond,
	})

	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	// The leaver waited 35s — past the queue's 30s timeout — so a sweep
	// tick removes it.
	require.Eventually(t, func() bool {
		for _, id := range bus.RemovedPlayers() {
			if id == "leaver" {
				return true
			}
		}
		return false
	}, 2*time.Second, 5*time.Millisecond, "the leaver was never removed")

	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not shut down after context cancellation")
	}

	// The waiter was just enqueued; it would take another 30s to age out,
	// far beyond this test, so it must not be removed.
	assert.NotContains(t, bus.RemovedPlayers(), "waiter")
}

// mustValue converts v into a structpb.Value.
func mustValue(t *testing.T, v any) *structpb.Value {
	t.Helper()
	value, err := structpb.NewValue(v)
	require.NoError(t, err)
	return value
}
