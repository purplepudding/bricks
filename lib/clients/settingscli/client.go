package settingscli

import (
	"context"

	settingsv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/settings"
	"github.com/purplepudding/bricks/lib/clients/grpccli"
	"google.golang.org/protobuf/types/known/structpb"
)

func New(cfg Config) (*Client, error) {
	cc, err := grpccli.New(cfg.Addr)
	if err != nil {
		return nil, err
	}

	return &Client{
		GlobalSettingsClient:  settingsv1.NewGlobalSettingsServiceClient(cc),
		ServiceSettingsClient: settingsv1.NewServiceSettingsServiceClient(cc),
		ItemParamtersClient:   settingsv1.NewItemParametersServiceClient(cc),
	}, nil
}

type Client struct {
	GlobalSettingsClient  settingsv1.GlobalSettingsServiceClient
	ServiceSettingsClient settingsv1.ServiceSettingsServiceClient
	ItemParamtersClient   settingsv1.ItemParametersServiceClient
}

// watchBuffer decouples the stream reader from the consumer by a few snapshots.
const watchBuffer = 8

// Watch streams the service's settings changes. The returned channel carries
// the full settings map on every event: the full current state when the
// stream connects, the full state after each change, and — when the stream
// breaks and the caller re-establishes it — a fresh full state. There are no
// sequence numbers, gap detection, or resume tokens: every event is complete,
// so a watcher converges on the latest settings without diff bookkeeping.
//
// The channel is closed when the stream ends (a break or cancellation) or when
// ctx is cancelled. The client does not reconnect on its own — a caller that
// wants a resilient watch re-establishes the stream (the service resends the
// full state on connect, so changes during a break are never lost). Cancel
// ctx to stop the watch and release its goroutine.
func (c *Client) Watch(ctx context.Context, service string) <-chan map[string]*structpb.Value {
	out := make(chan map[string]*structpb.Value, watchBuffer)

	go func() {
		defer close(out)

		stream, err := c.ServiceSettingsClient.WatchServiceSettings(ctx, &settingsv1.WatchServiceSettingsRequest{Service: service})
		if err != nil {
			return
		}

		for {
			resp, err := stream.Recv()
			if err != nil {
				// The stream ended — a break or a cancellation. Closing
				// the channel signals the caller to re-establish (or stop).
				return
			}

			select {
			case out <- resp.GetSettings():
			case <-ctx.Done():
				return
			}
		}
	}()

	return out
}
