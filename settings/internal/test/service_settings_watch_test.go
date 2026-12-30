package test

import (
	"context"
	"errors"
	"testing"
	"time"

	settingsv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/settings"
	"github.com/purplepudding/bricks/lib/clients/settingscli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/structpb"
)

// errWatchTimeout is returned by recvWatchEvent when no event arrives within
// the window — the negative-observation signal for watch tests.
var errWatchTimeout = errors.New("timed out waiting for watch event")

func TestIntegration_WatchServiceSettings(t *testing.T) {
	service := "watch-integration"
	otherService := "watch-integration-other"

	cc, err := grpc.NewClient("localhost:8080", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() {
		_ = cc.Close()
	}()

	cli := settingsv1.NewServiceSettingsServiceClient(cc)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Baseline write so the connect state is non-empty and assertable.
	_, err = cli.SetServiceSettings(ctx, &settingsv1.SetServiceSettingsRequest{
		Service: service,
		Settings: map[string]*structpb.Value{
			"baseline": structpb.NewStringValue("v0"),
		},
	})
	require.NoError(t, err)

	// Open the watch stream.
	stream, err := cli.WatchServiceSettings(ctx, &settingsv1.WatchServiceSettingsRequest{Service: service})
	require.NoError(t, err)

	// Full current state on connect.
	connectEvent, err := recvWatchEvent(stream, 10*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "v0", connectEvent.GetSettings()["baseline"].GetStringValue())

	// A change delivers the full map — including keys the write did not
	// touch.
	_, err = cli.SetServiceSettings(ctx, &settingsv1.SetServiceSettingsRequest{
		Service: service,
		Settings: map[string]*structpb.Value{
			"changed": structpb.NewStringValue("v1"),
		},
	})
	require.NoError(t, err)

	changeEvent, err := recvWatchEvent(stream, 10*time.Second)
	require.NoError(t, err)
	assert.Equal(t, "v0", changeEvent.GetSettings()["baseline"].GetStringValue())
	assert.Equal(t, "v1", changeEvent.GetSettings()["changed"].GetStringValue())

	// Settings outside the watch scope are not delivered: write another
	// service and observe no event on this watcher.
	_, err = cli.SetServiceSettings(ctx, &settingsv1.SetServiceSettingsRequest{
		Service: otherService,
		Settings: map[string]*structpb.Value{
			"unrelated": structpb.NewStringValue("x"),
		},
	})
	require.NoError(t, err)

	_, err = recvWatchEvent(stream, 300*time.Millisecond)
	assert.ErrorIs(t, err, errWatchTimeout)

	// Break the stream, change settings while broken, re-establish: the
	// fresh full state reflects every change that occurred during the break.
	cancel()
	_, err = cli.SetServiceSettings(context.WithoutCancel(ctx), &settingsv1.SetServiceSettingsRequest{
		Service: service,
		Settings: map[string]*structpb.Value{
			"during_break": structpb.NewStringValue("v2"),
		},
	})
	require.NoError(t, err)

	// Re-establish the watch on a fresh context.
	reconnectCtx, reconnectCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer reconnectCancel()
	reconnectStream, err := cli.WatchServiceSettings(reconnectCtx, &settingsv1.WatchServiceSettingsRequest{Service: service})
	require.NoError(t, err)

	reconnectEvent, err := recvWatchEvent(reconnectStream, 10*time.Second)
	require.NoError(t, err)
	reconnectSettings := reconnectEvent.GetSettings()
	assert.Equal(t, "v0", reconnectSettings["baseline"].GetStringValue())
	assert.Equal(t, "v1", reconnectSettings["changed"].GetStringValue())
	assert.Equal(t, "v2", reconnectSettings["during_break"].GetStringValue())
}

func TestIntegration_SettingsClientWatch(t *testing.T) {
	client, err := settingscli.New(settingscli.Config{Addr: "localhost:8080"})
	require.NoError(t, err)

	service := "client-watch-integration"

	// Baseline write so the connect state is non-empty and assertable.
	setupCtx, setupCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer setupCancel()
	_, err = client.ServiceSettingsClient.SetServiceSettings(setupCtx, &settingsv1.SetServiceSettingsRequest{
		Service: service,
		Settings: map[string]*structpb.Value{
			"baseline": structpb.NewStringValue("v0"),
		},
	})
	require.NoError(t, err)

	// Full state on connect, update on Set.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	watch := client.Watch(ctx, service)

	connectSnapshot := recvSnapshot(t, watch, 10*time.Second)
	assert.Equal(t, "v0", connectSnapshot["baseline"].GetStringValue())

	_, err = client.ServiceSettingsClient.SetServiceSettings(ctx, &settingsv1.SetServiceSettingsRequest{
		Service: service,
		Settings: map[string]*structpb.Value{
			"changed": structpb.NewStringValue("v1"),
		},
	})
	require.NoError(t, err)

	updateSnapshot := recvSnapshot(t, watch, 10*time.Second)
	assert.Equal(t, "v0", updateSnapshot["baseline"].GetStringValue())
	assert.Equal(t, "v1", updateSnapshot["changed"].GetStringValue())

	// Self-healing: break the watch, change settings while broken,
	// re-establish — the fresh full state reflects every change.
	cancel()
	for range watch {
		// Drain until the closed channel ends the range.
	}

	breakCtx, breakCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer breakCancel()
	_, err = client.ServiceSettingsClient.SetServiceSettings(breakCtx, &settingsv1.SetServiceSettingsRequest{
		Service: service,
		Settings: map[string]*structpb.Value{
			"during_break": structpb.NewStringValue("v2"),
		},
	})
	require.NoError(t, err)

	reconnectCtx, reconnectCancel := context.WithCancel(context.Background())
	defer reconnectCancel()

	watch2 := client.Watch(reconnectCtx, service)
	reconnectSnapshot := recvSnapshot(t, watch2, 10*time.Second)
	assert.Equal(t, "v0", reconnectSnapshot["baseline"].GetStringValue())
	assert.Equal(t, "v1", reconnectSnapshot["changed"].GetStringValue())
	assert.Equal(t, "v2", reconnectSnapshot["during_break"].GetStringValue())
}

// recvWatchEvent receives one watch event, failing the window with
// errWatchTimeout when no event arrives in time.
func recvWatchEvent(stream settingsv1.ServiceSettingsService_WatchServiceSettingsClient, window time.Duration) (*settingsv1.WatchServiceSettingsResponse, error) {
	type result struct {
		resp *settingsv1.WatchServiceSettingsResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := stream.Recv()
		done <- result{resp: resp, err: err}
	}()

	select {
	case r := <-done:
		return r.resp, r.err
	case <-time.After(window):
		return nil, errWatchTimeout
	}
}

// recvSnapshot reads one full-settings snapshot from a client watch channel,
// failing the test when none arrives in time.
func recvSnapshot(t *testing.T, snapshots <-chan map[string]*structpb.Value, window time.Duration) map[string]*structpb.Value {
	t.Helper()
	select {
	case snapshot := <-snapshots:
		return snapshot
	case <-time.After(window):
		t.Fatal("timed out waiting for settings snapshot")
		return nil
	}
}
