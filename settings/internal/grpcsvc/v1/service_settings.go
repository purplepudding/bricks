package v1

import (
	"context"

	settingsv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/settings"
	"google.golang.org/protobuf/types/known/structpb"
)

var _ settingsv1.ServiceSettingsServiceServer = (*ServiceSettingsService)(nil)

type ServiceSettingsService struct {
	settingsv1.UnimplementedServiceSettingsServiceServer

	serviceSettings ServiceSettingsLogic
}

func NewServiceSettingsService(serviceSettings ServiceSettingsLogic) *ServiceSettingsService {
	return &ServiceSettingsService{
		serviceSettings: serviceSettings,
	}
}

func (g *ServiceSettingsService) GetServiceSettings(ctx context.Context, req *settingsv1.GetServiceSettingsRequest) (*settingsv1.GetServiceSettingsResponse, error) {
	settings, err := g.serviceSettings.GetForService(ctx, req.Service)
	if err != nil {
		//TODO handle proper error cases
		return nil, err
	}

	return &settingsv1.GetServiceSettingsResponse{
		Settings: settings,
	}, nil
}

func (g *ServiceSettingsService) SetServiceSettings(ctx context.Context, request *settingsv1.SetServiceSettingsRequest) (*settingsv1.SetServiceSettingsResponse, error) {
	if err := g.serviceSettings.SetForService(ctx, request.Service, request.Settings); err != nil {
		//TODO handle proper error cases
		return nil, err
	}

	return &settingsv1.SetServiceSettingsResponse{}, nil
}

// WatchServiceSettings streams the watched service's settings changes: the
// full current state on connect, then the full state after every change.
// The stream is self-healing — a watcher that reconnects receives a fresh
// full state — so changes during a break are never lost and no diff or
// resume bookkeeping is needed.
func (g *ServiceSettingsService) WatchServiceSettings(request *settingsv1.WatchServiceSettingsRequest, stream settingsv1.ServiceSettingsService_WatchServiceSettingsServer) error {
	sub, err := g.serviceSettings.WatchForService(stream.Context(), request.Service)
	if err != nil {
		//TODO handle proper error cases
		return err
	}
	defer sub.Close()

	for {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case snapshot := <-sub.Events():
			if err := stream.Send(&settingsv1.WatchServiceSettingsResponse{Settings: snapshot}); err != nil {
				return err
			}
		}
	}
}

// SettingsSubscription is a watch handle on a service's settings changes,
// returned by ServiceSettingsLogic.WatchForService. Events delivers full
// settings snapshots — the first is the state at subscribe time — and Close
// unregisters the watch. The handle's package-neutral shape keeps the core
// logic free to own the subscription type.
type SettingsSubscription interface {
	Events() <-chan map[string]*structpb.Value
	Close()
}

type ServiceSettingsLogic interface {
	GetForService(ctx context.Context, service string) (map[string]*structpb.Value, error)
	SetForService(ctx context.Context, service string, settings map[string]*structpb.Value) error
	WatchForService(ctx context.Context, service string) (SettingsSubscription, error)
}
