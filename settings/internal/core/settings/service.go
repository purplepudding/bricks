package settings

import (
	"context"
	"log/slog"

	v1 "github.com/purplepudding/bricks/settings/internal/grpcsvc/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

var _ v1.ServiceSettingsLogic = (*ServiceSettingsLogic)(nil)

type ServiceSettingsLogic struct {
	globalSettings GlobalSettings
	store          ServiceSettingsStore
	notifier       *ChangeNotifier
}

func NewServiceSettingsLogic(globalSettings GlobalSettings, store ServiceSettingsStore) *ServiceSettingsLogic {
	return &ServiceSettingsLogic{store: store, globalSettings: globalSettings, notifier: NewChangeNotifier()}
}

func (logic *ServiceSettingsLogic) GetForService(ctx context.Context, service string) (map[string]*structpb.Value, error) {
	globals, err := logic.globalSettings.Get(ctx)
	if err != nil {
		//TODO sentinels and wrapping
		return nil, err
	}

	settings, err := logic.store.Get(ctx, service)
	if err != nil {
		//TODO sentinels and wrapping
		return nil, err
	}

	// Override globals with service-specific settings
	for k, v := range settings {
		globals[k] = v
	}

	return globals, nil
}

// SetForService writes settings into the service's store entry and fans the
// post-write store view out to watchers of the service's settings. The store
// is merge-only (HMSET), so the written map alone is not the full state: the
// read-back after the write is what watchers receive. Watchers get the raw
// per-service store view, never the globals-merged view (design D4).
func (logic *ServiceSettingsLogic) SetForService(ctx context.Context, service string, settings map[string]*structpb.Value) error {
	if err := logic.store.Set(ctx, service, settings); err != nil {
		return err
	}

	view, err := logic.store.Get(ctx, service)
	if err != nil {
		// The write succeeded; a failed read-back only means watchers
		// miss this change — they converge on the next change or on a
		// reconnect, which carries a fresh full state.
		slog.Error("error reading settings after write for change notification", "service", service, "err", err)
		return nil
	}

	logic.notifier.Notify(service, view)
	return nil
}

// WatchForService streams the service's full settings state: the current
// state on connect, then the full state after every change (design D2). The
// subscription is registered before the connect state is read, so a change
// landing during the read is never missed; every event carries the full
// per-service store view, never the globals-merged view (design D4).
func (logic *ServiceSettingsLogic) WatchForService(ctx context.Context, service string) (v1.SettingsSubscription, error) {
	sub := logic.notifier.Subscribe(service)

	// Seed the subscription with the connect state, holding the
	// subscription's delivery lock across the read: a change landing
	// during the read cannot have its notification delivered ahead of the
	// seed, so the watcher's events are always ordered oldest-to-newest.
	sub.mu.Lock()
	view, err := logic.store.Get(ctx, service)
	if err != nil {
		sub.mu.Unlock()
		sub.Close()
		return nil, err
	}
	sub.sendLocked(view)
	sub.mu.Unlock()

	return sub, nil
}

type GlobalSettings interface {
	Get(ctx context.Context) (map[string]*structpb.Value, error)
}

type ServiceSettingsStore interface {
	Get(ctx context.Context, collection string) (map[string]*structpb.Value, error)
	Set(ctx context.Context, collection string, settings map[string]*structpb.Value) error
}
