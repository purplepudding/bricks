package main

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	settingsv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/settings"
	"github.com/purplepudding/bricks/lib/clients/settingscli"
	"github.com/purplepudding/bricks/matchmaking/internal/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

var _ settingsv1.ServiceSettingsServiceServer = (*fakeSettingsService)(nil)

// fakeSettingsService is an in-memory stand-in for the settings service. Its
// store is merge-only like the real one — a write preserves the keys the
// write does not carry — so the test can prove the seed's idempotency and
// its preservation of other settings.
type fakeSettingsService struct {
	settingsv1.UnimplementedServiceSettingsServiceServer

	mu          sync.Mutex
	collections map[string]map[string]*structpb.Value
}

func (f *fakeSettingsService) GetServiceSettings(_ context.Context, req *settingsv1.GetServiceSettingsRequest) (*settingsv1.GetServiceSettingsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	view, ok := f.collections[req.GetService()]
	if !ok {
		view = map[string]*structpb.Value{}
	}
	return &settingsv1.GetServiceSettingsResponse{Settings: cloneSettings(view)}, nil
}

func (f *fakeSettingsService) SetServiceSettings(_ context.Context, req *settingsv1.SetServiceSettingsRequest) (*settingsv1.SetServiceSettingsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	view, ok := f.collections[req.GetService()]
	if !ok {
		view = map[string]*structpb.Value{}
		f.collections[req.GetService()] = view
	}
	for k, v := range req.GetSettings() {
		view[k] = v
	}
	return &settingsv1.SetServiceSettingsResponse{}, nil
}

func (f *fakeSettingsService) WatchServiceSettings(_ *settingsv1.WatchServiceSettingsRequest, _ settingsv1.ServiceSettingsService_WatchServiceSettingsServer) error {
	// The seeder never watches; the method exists to satisfy the interface.
	return status.Error(codes.Unimplemented, "watching is not part of seeding")
}

// view returns a copy of the service's stored settings.
func (f *fakeSettingsService) view(service string) map[string]*structpb.Value {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cloneSettings(f.collections[service])
}

func cloneSettings(settings map[string]*structpb.Value) map[string]*structpb.Value {
	view := make(map[string]*structpb.Value, len(settings))
	for k, v := range settings {
		view[k] = v
	}
	return view
}

// serveFakeSettings serves the fake settings service on a fresh local port
// and returns a settings client pointed at it — the real client stack over
// the real network, the same way the seeder meets the real service.
func serveFakeSettings(t *testing.T, fake *fakeSettingsService) *settingscli.Client {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := grpc.NewServer()
	settingsv1.RegisterServiceSettingsServiceServer(srv, fake)

	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		_ = lis.Close()
		srv.GracefulStop()
	})

	cli, err := settingscli.New(settingscli.Config{Addr: lis.Addr().String()})
	require.NoError(t, err)
	return cli
}

// TestSeedFlow verifies the seeder's full flow: the seed writes the default
// queue registry, the write preserves an unrelated setting (the merge-only
// store the seed relies on), the read-back registry parses into the seeded
// default queue at today's behavior (design D10 parity), and seeding again
// is idempotent.
func TestSeedFlow(t *testing.T) {
	fake := &fakeSettingsService{
		collections: map[string]map[string]*structpb.Value{
			settingsServiceName: {
				"serving_addr": structpb.NewStringValue(":8080"),
			},
		},
	}
	cli := serveFakeSettings(t, fake)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	require.NoError(t, seed(ctx, cli), "the seed must succeed against the settings service")

	// The seed landed: the queues key carries the seeded registry, and the
	// unrelated setting survived.
	view := fake.view(settingsServiceName)
	require.Contains(t, view, registry.SettingsKey, "the seed must write the queues key")
	assert.Equal(t, ":8080", view["serving_addr"].GetStringValue(),
		"the merge-only store must preserve settings the seed does not carry")

	// The read-back registry parses and carries the default queue at today's
	// behavior: matches complete at the old match size.
	reg, err := registry.ParseRegistry(view)
	require.NoError(t, err)
	require.Equal(t, 1, reg.Len())
	queue, ok := reg.Get(registry.DefaultQueueID)
	require.True(t, ok)
	assert.Equal(t, int32(2), queue.MatchSize())

	// Idempotent: seeding again leaves the same state — the same single
	// queue, still preserving the unrelated setting.
	require.NoError(t, seed(ctx, cli), "re-seeding must succeed")
	view = fake.view(settingsServiceName)
	require.Len(t, view, 2, "the queues key and the unrelated setting, no more")
	reg, err = registry.ParseRegistry(view)
	require.NoError(t, err)
	require.Equal(t, 1, reg.Len())
	queue, ok = reg.Get(registry.DefaultQueueID)
	require.True(t, ok)
	assert.Equal(t, int32(2), queue.MatchSize())
}
