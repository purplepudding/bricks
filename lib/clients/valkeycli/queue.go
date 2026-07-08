package valkeycli

import (
	"context"

	"github.com/valkey-io/valkey-go"
	"github.com/vmihailenco/msgpack/v5"
)

// Enqueue msgpacks an item and adds it to the queue
func (s *Client) Enqueue(ctx context.Context, queue string, value any) error {
	b, err := msgpack.Marshal(value)
	if err != nil {
		return err
	}

	// Use RPUSH to add item to the end of the queue
	result := s.Client.Do(ctx, s.Client.B().Rpush().Key(queue).Element(valkey.BinaryString(b)).Build())
	return result.Error()
}

// Dequeue removes, unpacks, and returns the first item from the queue
func (s *Client) Dequeue(ctx context.Context, queue string, target any) error {
	// Use LPOP to get the first item from the list
	result, err := s.Client.Do(ctx, s.Client.B().Lpop().Key(queue).Build()).AsBytes()
	if err != nil {
		return err
	}

	if err := msgpack.Unmarshal(result, target); err != nil {
		return err
	}

	return nil
}
