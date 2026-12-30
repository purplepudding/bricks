package settings

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// fakeServiceStore is an in-memory ServiceSettingsStore with merge-only Set
// semantics, mirroring the valkey-backed store's HMSET behavior.
type fakeServiceStore struct {
	mu      sync.Mutex
	entries map[string]map[string]*structpb.Value
	getErr  error
}

func (f *fakeServiceStore) Get(ctx context.Context, collection string) (map[string]*structpb.Value, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	entries := f.entries[collection]
	out := make(map[string]*structpb.Value, len(entries))
	for k, v := range entries {
		out[k] = v
	}
	return out, nil
}

func (f *fakeServiceStore) Set(ctx context.Context, collection string, settings map[string]*structpb.Value) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.entries == nil {
		f.entries = make(map[string]map[string]*structpb.Value)
	}
	entries := f.entries[collection]
	if entries == nil {
		entries = make(map[string]*structpb.Value)
		f.entries[collection] = entries
	}
	for k, v := range settings {
		entries[k] = v
	}
	return nil
}

type fakeGlobalSettings struct {
	settings map[string]*structpb.Value
}

func (f fakeGlobalSettings) Get(ctx context.Context) (map[string]*structpb.Value, error) {
	out := make(map[string]*structpb.Value, len(f.settings))
	for k, v := range f.settings {
		out[k] = v
	}
	return out, nil
}

func TestWatchForServiceSeedsConnectStateThenStreamsChanges(t *testing.T) {
	store := &fakeServiceStore{
		entries: map[string]map[string]*structpb.Value{
			"matchmaking": {
				"serving_addr": structpb.NewStringValue(":8080"),
			},
		},
	}
	logic := NewServiceSettingsLogic(fakeGlobalSettings{}, store)

	sub, err := logic.WatchForService(context.Background(), "matchmaking")
	require.NoError(t, err)
	defer sub.Close()

	// The connect state: the full current store view.
	seed := requireSnapshot(t, sub.Events())
	assert.Equal(t, ":8080", seed["serving_addr"].GetStringValue())
	assert.Len(t, seed, 1)

	// A change delivers the full post-write store view, including keys the
	// write did not touch.
	err = logic.SetForService(context.Background(), "matchmaking", map[string]*structpb.Value{
		"queues": structpb.NewStringValue("[default]"),
	})
	require.NoError(t, err)

	updated := requireSnapshot(t, sub.Events())
	assert.Equal(t, ":8080", updated["serving_addr"].GetStringValue())
	assert.Equal(t, "[default]", updated["queues"].GetStringValue())
	assert.Len(t, updated, 2)
}

func TestWatchForServiceCarriesRawStoreViewNotGlobals(t *testing.T) {
	// Design D4: watch events carry the raw per-service store view, never
	// the globals-merged view.
	store := &fakeServiceStore{}
	globals := fakeGlobalSettings{
		settings: map[string]*structpb.Value{
			"global_key": structpb.NewStringValue("global"),
		},
	}
	logic := NewServiceSettingsLogic(globals, store)

	sub, err := logic.WatchForService(context.Background(), "matchmaking")
	require.NoError(t, err)
	defer sub.Close()

	// GetForService merges globals over the service view — but the watch
	// stream must not.
	seed := requireSnapshot(t, sub.Events())
	assert.Empty(t, seed)

	require.NoError(t, logic.SetForService(context.Background(), "matchmaking", map[string]*structpb.Value{
		"service_key": structpb.NewStringValue("service"),
	}))

	snapshot := requireSnapshot(t, sub.Events())
	assert.Equal(t, "service", snapshot["service_key"].GetStringValue())
	assert.NotContains(t, snapshot, "global_key")
}

func TestSetForServiceToleratesReadBackFailure(t *testing.T) {
	store := &fakeServiceStore{}
	logic := NewServiceSettingsLogic(fakeGlobalSettings{}, store)

	sub, err := logic.WatchForService(context.Background(), "matchmaking")
	require.NoError(t, err)
	defer sub.Close()
	requireSnapshot(t, sub.Events()) // connect state

	// The write succeeds even when the post-write read-back fails: failing
	// the write would ask the caller to retry a write that already landed.
	// Watchers miss the change and converge on the next one.
	store.getErr = errors.New("valkey down")
	err = logic.SetForService(context.Background(), "matchmaking", map[string]*structpb.Value{
		"queues": structpb.NewStringValue("[default]"),
	})
	require.NoError(t, err)
	requireNoSnapshot(t, sub.Events(), 50*time.Millisecond)

	// The write is visible once the store recovers.
	store.getErr = nil
	view, err := store.Get(context.Background(), "matchmaking")
	require.NoError(t, err)
	assert.Equal(t, "[default]", view["queues"].GetStringValue())
}

func TestWatchForServiceStoreErrorUnregisters(t *testing.T) {
	store := &fakeServiceStore{getErr: errors.New("valkey down")}
	logic := NewServiceSettingsLogic(fakeGlobalSettings{}, store)

	sub, err := logic.WatchForService(context.Background(), "matchmaking")
	require.Error(t, err)
	assert.Nil(t, sub)

	// The failed subscription is unregistered: nothing leaks into the
	// notifier's bookkeeping.
	assert.Empty(t, logic.notifier.subscribers["matchmaking"])
}

// requireSnapshot reads one snapshot from a subscription channel, failing the
// test if none arrives in time.
func requireSnapshot(t *testing.T, events <-chan map[string]*structpb.Value) map[string]*structpb.Value {
	t.Helper()
	select {
	case snapshot := <-events:
		return snapshot
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for settings snapshot")
		return nil
	}
}

// requireNoSnapshot asserts the channel receives no snapshot within d.
func requireNoSnapshot(t *testing.T, events <-chan map[string]*structpb.Value, d time.Duration) {
	t.Helper()
	select {
	case snapshot := <-events:
		t.Fatalf("unexpected settings snapshot: %v", snapshot)
	case <-time.After(d):
	}
}
