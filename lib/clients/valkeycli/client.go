package valkeycli

import (
	"fmt"
	"log/slog"

	"github.com/cenkalti/backoff/v4"
	"github.com/valkey-io/valkey-go"
)

// New creates a new ValkeyClient with proper error handling and connection retry
func New(cfg Config) *Client {
	var valkeyCli valkey.Client

	err := backoff.Retry(func() error {
		cli, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{cfg.Addr}})
		if err != nil {
			slog.Error("error connecting to valkey, backing off and retrying", "err", err)
			return err
		}

		valkeyCli = cli
		return nil
	}, backoff.WithMaxRetries(backoff.NewExponentialBackOff(), 5))
	if err != nil {
		panic(fmt.Sprintf("valkey unavailable %v", cfg))
	}

	// Return a properly initialized Client
	return &Client{
		Client: valkeyCli,
	}
}

// Client is a unified interface for interacting with Valkey
// It provides methods for common operations like setting, getting, and deleting data
// All methods are safe to call concurrently
type Client struct {
	valkey.Client
}
