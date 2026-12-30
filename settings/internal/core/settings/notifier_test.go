package settings

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestNotifierFansOutToEveryWatcherOfAService(t *testing.T) {
	n := NewChangeNotifier()

	subA1 := n.Subscribe("matchmaking")
	subA2 := n.Subscribe("matchmaking")
	subB := n.Subscribe("persistence")

	n.Notify("matchmaking", map[string]*structpb.Value{
		"queues": structpb.NewStringValue("[default]"),
	})

	for _, sub := range []*Subscription{subA1, subA2} {
		snapshot := requireSnapshot(t, sub.Events())
		assert.Equal(t, "[default]", snapshot["queues"].GetStringValue())
	}

	// A watcher of another service is not notified.
	requireNoSnapshot(t, subB.Events(), 50*time.Millisecond)
}

func TestNotifierCloseUnregisters(t *testing.T) {
	n := NewChangeNotifier()

	sub := n.Subscribe("matchmaking")
	sub.Close()
	sub.Close() // idempotent

	n.Notify("matchmaking", map[string]*structpb.Value{
		"queues": structpb.NewStringValue("[default]"),
	})

	requireNoSnapshot(t, sub.Events(), 50*time.Millisecond)
	assert.Empty(t, n.subscribers["matchmaking"])
}

func TestNotifierSlowWatcherConvergesOnLatest(t *testing.T) {
	n := NewChangeNotifier()
	sub := n.Subscribe("matchmaking")

	// A watcher that never reads: every snapshot past the buffer drops the
	// oldest, so the channel ends up holding the newest ones. Snapshots are
	// full state, so dropping stale ones is information-free.
	for i := range 2*eventBuffer + 5 {
		n.Notify("matchmaking", map[string]*structpb.Value{
			"n": structpb.NewStringValue(strconv.Itoa(i)),
		})
	}

	var last map[string]*structpb.Value
	for range eventBuffer {
		last = <-sub.Events()
	}

	assert.Equal(t, strconv.Itoa(2*eventBuffer+4), last["n"].GetStringValue())
}

func TestNotifierConcurrentWatchersAndNotifications(t *testing.T) {
	n := NewChangeNotifier()

	var wg sync.WaitGroup
	const watchers = 8
	const notifications = 64

	for range watchers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sub := n.Subscribe("matchmaking")
			defer sub.Close()
			for j := range notifications {
				n.Notify("matchmaking", map[string]*structpb.Value{
					"n": structpb.NewStringValue(strconv.Itoa(j)),
				})
			}
		}()
	}

	wg.Wait()
	// No deadlock, no panic, no leaked bookkeeping: every subscription
	// closed with its watcher.
	assert.Empty(t, n.subscribers["matchmaking"])
}
