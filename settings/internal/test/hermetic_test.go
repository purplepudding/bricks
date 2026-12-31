package test

import (
	"context"
	"net"
	"sync"
	"testing"

	settingsv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/settings"
	"github.com/purplepudding/bricks/settings/internal/core/settings"
	v1 "github.com/purplepudding/bricks/settings/internal/grpcsvc/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/structpb"
)

// memSettingsStore is an in-memory settings store with merge-only Set
// semantics, mirroring the valkey-backed store's HMSET behavior. One
// instance implements both the global and service store interfaces, keyed
// by collection.
type memSettingsStore struct {
	mu          sync.Mutex
	collections map[string]map[string]*structpb.Value
}

var _ settings.GlobalSettingsStore = (*memSettingsStore)(nil)
var _ settings.ServiceSettingsStore = (*memSettingsStore)(nil)

func (s *memSettingsStore) Get(ctx context.Context, collection string) (map[string]*structpb.Value, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]*structpb.Value, len(s.collections[collection]))
	for k, v := range s.collections[collection] {
		out[k] = v
	}
	return out, nil
}

func (s *memSettingsStore) Set(ctx context.Context, collection string, values map[string]*structpb.Value) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.collections == nil {
		s.collections = make(map[string]map[string]*structpb.Value)
	}
	entries := s.collections[collection]
	if entries == nil {
		entries = make(map[string]*structpb.Value)
		s.collections[collection] = entries
	}
	for k, v := range values {
		entries[k] = v
	}
	return nil
}

// hermeticSettings bundles the clients and address of an in-process
// settings service, standing up the real gRPC wiring over a loopback
// listener so integration tests verify the actual service without a
// deployed cluster.
type hermeticSettings struct {
	addr    string
	global  settingsv1.GlobalSettingsServiceClient
	service settingsv1.ServiceSettingsServiceClient
}

// newHermeticSettings starts the real settings service in-process — the
// same core logic and gRPC services the deployment wires — over a fresh
// loopback listener backed by an in-memory store. Each call gets its own
// service instance and store, so tests are isolated from each other.
func newHermeticSettings(t *testing.T) *hermeticSettings {
	t.Helper()

	store := &memSettingsStore{}
	globalLogic := settings.NewGlobalSettingsLogic(store)
	serviceLogic := settings.NewServiceSettingsLogic(globalLogic, store)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := grpc.NewServer()
	settingsv1.RegisterGlobalSettingsServiceServer(srv, v1.NewGlobalSettingsService(globalLogic))
	settingsv1.RegisterServiceSettingsServiceServer(srv, v1.NewServiceSettingsService(serviceLogic))

	// Cleanup runs LIFO: the client connection registered after the server
	// closes first, so the server shuts down with no clients attached.
	t.Cleanup(func() { srv.GracefulStop() })

	go func() { _ = srv.Serve(lis) }()

	cc, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })

	return &hermeticSettings{
		addr:    lis.Addr().String(),
		global:  settingsv1.NewGlobalSettingsServiceClient(cc),
		service: settingsv1.NewServiceSettingsServiceClient(cc),
	}
}
