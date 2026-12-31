package registry

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// snapshot builds a settings snapshot whose `queues` key carries the given
// queue objects, preserving order.
func snapshot(t *testing.T, queues ...map[string]any) map[string]*structpb.Value {
	t.Helper()

	entries := make([]any, 0, len(queues))
	for _, queue := range queues {
		entries = append(entries, queue)
	}

	value, err := structpb.NewValue(entries)
	require.NoError(t, err)
	return map[string]*structpb.Value{SettingsKey: value}
}

func defaultQueue(queueID string) map[string]any {
	return map[string]any{
		FieldQueueID: queueID,
		FieldTeams: []any{
			map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)},
			map[string]any{FieldTeamLabel: "blue", FieldTeamSize: float64(2)},
		},
	}
}

func TestParseRegistry_Valid(t *testing.T) {
	settings := snapshot(t,
		map[string]any{
			FieldQueueID: "ranked",
			FieldTeams: []any{
				map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(4)},
				map[string]any{FieldTeamLabel: "blue", FieldTeamSize: float64(2)},
			},
			FieldExternalMatchmaking:  "external.internal:8080",
			FieldAllocatorAddr:        "allocator.internal:8080",
			FieldPlayerRetryCap:       float64(5),
			FieldAllocationRetryCap:   float64(7),
			FieldLeaverTimeout:        "45s",
			FieldLeaverPatchiness:     "10s",
			FieldWorkerConcurrency:    float64(3),
			FieldAllocatorConcurrency: float64(2),
		},
		defaultQueue(DefaultQueueID),
	)

	registry, err := ParseRegistry(settings)
	require.NoError(t, err)
	require.Equal(t, 2, registry.Len())

	ranked, ok := registry.Get("ranked")
	require.True(t, ok)
	assert.Equal(t, "ranked", ranked.QueueID)
	assert.Equal(t, []Team{{Label: "red", Size: 4}, {Label: "blue", Size: 2}}, ranked.Teams)
	assert.Equal(t, int32(6), ranked.MatchSize()) // match size derives from teams
	assert.Equal(t, "external.internal:8080", ranked.ExternalMatchmakingAddr)
	assert.Equal(t, "allocator.internal:8080", ranked.AllocatorAddr)
	assert.Equal(t, int32(5), ranked.PlayerRetryCap)
	assert.Equal(t, int32(7), ranked.AllocationRetryCap)
	assert.Equal(t, 45*time.Second, ranked.LeaverTimeout)
	assert.Equal(t, 10*time.Second, ranked.LeaverPatchiness)
	assert.Equal(t, int32(3), ranked.WorkerConcurrency)
	assert.Equal(t, int32(2), ranked.AllocatorConcurrency)

	// The minimal queue takes the documented defaults.
	fallback, ok := registry.Get(DefaultQueueID)
	require.True(t, ok)
	assert.Equal(t, int32(DefaultPlayerRetryCap), fallback.PlayerRetryCap)
	assert.Equal(t, int32(DefaultAllocationRetryCap), fallback.AllocationRetryCap)
	assert.Equal(t, int32(DefaultConcurrency), fallback.WorkerConcurrency)
	assert.Equal(t, int32(DefaultConcurrency), fallback.AllocatorConcurrency)
	assert.Equal(t, DefaultLeaverTimeout, fallback.LeaverTimeout)
	assert.Equal(t, DefaultLeaverPatchiness, fallback.LeaverPatchiness)
	assert.Empty(t, fallback.ExternalMatchmakingAddr)
	assert.Empty(t, fallback.AllocatorAddr)

	// Registry order preserves the settings list order.
	assert.Equal(t, []string{"ranked", DefaultQueueID}, queueIDs(registry))

	assert.True(t, registry.Has(DefaultQueueID))
	assert.False(t, registry.Has("missing"))
	_, ok = registry.Get("missing")
	assert.False(t, ok)
}

func TestParseRegistry_EmptyList(t *testing.T) {
	// Every queue retired: an empty list is a valid, empty registry.
	emptyList, err := structpb.NewValue([]any{})
	require.NoError(t, err)
	settings := map[string]*structpb.Value{SettingsKey: emptyList}

	registry, err := ParseRegistry(settings)
	require.NoError(t, err)
	assert.Equal(t, 0, registry.Len())
	assert.Empty(t, registry.Queues())
}

func TestParseRegistry_Invalid(t *testing.T) {
	tests := []struct {
		name    string
		build   func(t *testing.T) map[string]*structpb.Value
		wantErr string
	}{
		{
			name: "missing queue id",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldTeams: []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)}},
				})
			},
			wantErr: FieldQueueID + " is required",
		},
		{
			name: "empty queue id",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID: "",
					FieldTeams:   []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)}},
				})
			},
			wantErr: "must not be empty",
		},
		{
			name: "queue id not nats-safe",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID: "my queue",
					FieldTeams:   []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)}},
				})
			},
			wantErr: "invalid queue id",
		},
		{
			name: "duplicate queue id",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, defaultQueue("ranked"), defaultQueue("ranked"))
			},
			wantErr: "duplicate queue id",
		},
		{
			name: "duplicate team label",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID: "ranked",
					FieldTeams: []any{
						map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)},
						map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)},
					},
				})
			},
			wantErr: "duplicate team label",
		},
		{
			name: "empty team label",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID: "ranked",
					FieldTeams:   []any{map[string]any{FieldTeamLabel: "", FieldTeamSize: float64(2)}},
				})
			},
			wantErr: "must not be empty",
		},
		{
			name: "non-positive team size",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID: "ranked",
					FieldTeams:   []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(0)}},
				})
			},
			wantErr: "size must be positive",
		},
		{
			name: "negative team size",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID: "ranked",
					FieldTeams:   []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(-1)}},
				})
			},
			wantErr: "size must be positive",
		},
		{
			name: "missing teams",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{FieldQueueID: "ranked"})
			},
			wantErr: FieldTeams + " is required",
		},
		{
			name: "empty teams",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID: "ranked",
					FieldTeams:   []any{},
				})
			},
			wantErr: "at least one team",
		},
		{
			name: "missing team size",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID: "ranked",
					FieldTeams:   []any{map[string]any{FieldTeamLabel: "red"}},
				})
			},
			wantErr: FieldTeamSize + " is required",
		},
		{
			name: "fractional team size",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID: "ranked",
					FieldTeams:   []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2.5)}},
				})
			},
			wantErr: "whole number",
		},
		{
			name: "team size of the wrong type",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID: "ranked",
					FieldTeams:   []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: "2"}},
				})
			},
			wantErr: "must be a number",
		},
		{
			name: "invalid leaver timeout",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID:       "ranked",
					FieldTeams:         []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)}},
					FieldLeaverTimeout: "30 seconds",
				})
			},
			wantErr: "not a valid duration",
		},
		{
			name: "negative leaver timeout",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID:       "ranked",
					FieldTeams:         []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)}},
					FieldLeaverTimeout: "-5s",
				})
			},
			wantErr: "must not be negative",
		},
		{
			name: "negative retry cap",
			build: func(t *testing.T) map[string]*structpb.Value {
				return snapshot(t, map[string]any{
					FieldQueueID:        "ranked",
					FieldTeams:          []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)}},
					FieldPlayerRetryCap: float64(-1),
				})
			},
			wantErr: "must not be negative",
		},
		{
			name: "queue entry not an object",
			build: func(t *testing.T) map[string]*structpb.Value {
				value, err := structpb.NewValue([]any{float64(1)})
				require.NoError(t, err)
				return map[string]*structpb.Value{SettingsKey: value}
			},
			wantErr: "queue entry must be an object",
		},
		{
			name: "queues value not a list",
			build: func(t *testing.T) map[string]*structpb.Value {
				return map[string]*structpb.Value{SettingsKey: structpb.NewStringValue("ranked")}
			},
			wantErr: "must be a list of queue objects",
		},
		{
			name:    "queues key missing",
			build:   func(t *testing.T) map[string]*structpb.Value { return map[string]*structpb.Value{} },
			wantErr: `settings "queues" is missing`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry, err := ParseRegistry(tt.build(t))
			require.Error(t, err)
			assert.Nil(t, registry)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestLive_LastGoodRetained(t *testing.T) {
	live := NewLive()

	// Starts empty: zero queues until the first successful application.
	assert.Equal(t, 0, live.Current().Len())

	// A valid update is applied.
	require.NoError(t, live.Apply(snapshot(t, defaultQueue("ranked"), defaultQueue(DefaultQueueID))))
	assert.Equal(t, 2, live.Current().Len())
	current := live.Current()
	assert.True(t, current.Has("ranked"))
	assert.True(t, current.Has(DefaultQueueID))

	// Invalid updates are rejected: the last-good registry is retained and
	// the error describes the rejection.
	invalid := []map[string]*structpb.Value{
		snapshot(t, map[string]any{
			FieldQueueID: "broken",
			FieldTeams: []any{
				map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)},
				map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)}, // duplicate label
			},
		}),
		snapshot(t, map[string]any{
			FieldQueueID: "broken",
			FieldTeams:   []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(0)}}, // non-positive size
		}),
		snapshot(t, map[string]any{
			FieldTeams: []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)}}, // missing queue id
		}),
		nil, // no queues key at all
	}
	for _, settings := range invalid {
		err := live.Apply(settings)
		require.Error(t, err)

		// Last-good retained: same queues, same order, untouched values.
		assert.Equal(t, current, live.Current())
		assert.Equal(t, []string{"ranked", DefaultQueueID}, queueIDs(live.Current()))
	}

	// A valid replacement still applies after rejections.
	require.NoError(t, live.Apply(snapshot(t, defaultQueue("only"))))
	assert.Equal(t, []string{"only"}, queueIDs(live.Current()))

	// Retiring every queue (empty list) is a valid application.
	emptyList, err := structpb.NewValue([]any{})
	require.NoError(t, err)
	require.NoError(t, live.Apply(map[string]*structpb.Value{SettingsKey: emptyList}))
	assert.Equal(t, 0, live.Current().Len())
}

// TestLive_ChangedSignalsOnApply verifies the update signal a registry
// watcher (the supervisor) converges on: every successful application signals
// the channel, an application that fails validation does not, and the signal
// coalesces — a pending signal guarantees a reconcile that reads the full
// current registry anyway.
func TestLive_ChangedSignalsOnApply(t *testing.T) {
	live := NewLive()
	changes := live.Changed()

	// No signal before any application.
	select {
	case <-changes:
		t.Fatal("changed signaled before any application")
	default:
	}

	// A valid application signals.
	require.NoError(t, live.Apply(snapshot(t, defaultQueue("alpha"))))
	select {
	case <-changes:
	default:
		t.Fatal("changed not signaled after a valid application")
	}

	// The signal coalesces: an application arriving while a signal is pending
	// never blocks, and the pending signal drains as one — a reconcile reads
	// the full current registry regardless of how many applications landed.
	require.NoError(t, live.Apply(snapshot(t, defaultQueue("beta"))))
	require.NoError(t, live.Apply(snapshot(t, defaultQueue("gamma"))))
	select {
	case <-changes:
	default:
		t.Fatal("changed not signaled after the pending applications")
	}
	select {
	case <-changes:
		t.Fatal("coalesced signals did not collapse into one")
	default:
	}
	assert.Equal(t, []string{"gamma"}, queueIDs(live.Current()))

	// An invalid application is rejected: no signal, last-good retained.
	err := live.Apply(snapshot(t, map[string]any{
		FieldQueueID: "broken",
		FieldTeams:   []any{map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(0)}},
	}))
	require.Error(t, err)
	select {
	case <-changes:
		t.Fatal("changed signaled for a rejected application")
	default:
	}
	assert.Equal(t, []string{"gamma"}, queueIDs(live.Current()))
}

func TestNewRegistry_InvalidIDs(t *testing.T) {
	_, err := NewRegistry([]Queue{{QueueID: ""}})
	require.Error(t, err)
	assert.ErrorContains(t, err, "must not be empty")

	_, err = NewRegistry([]Queue{{QueueID: "bad id"}})
	require.Error(t, err)
	assert.ErrorContains(t, err, "invalid queue id")

	_, err = NewRegistry([]Queue{{QueueID: "a"}, {QueueID: "a"}})
	require.Error(t, err)
	assert.ErrorContains(t, err, "duplicate queue id")
}

func queueIDs(r *Registry) []string {
	ids := make([]string, 0, r.Len())
	for _, queue := range r.Queues() {
		ids = append(ids, queue.QueueID)
	}
	return ids
}
