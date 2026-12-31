package registry

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// getResult is one scripted GetSettings outcome: a snapshot, an error, or both.
type getResult struct {
	settings map[string]*structpb.Value
	err      error
}

type watchHandle struct {
	ch        chan map[string]*structpb.Value
	closeOnce sync.Once
}

func (h *watchHandle) send(snapshot map[string]*structpb.Value) {
	h.ch <- snapshot
}

func (h *watchHandle) close() {
	h.closeOnce.Do(func() { close(h.ch) })
}

// fakeReader is a scripted SettingsReader: GetSettings returns the scripted
// results in order (repeating the last one), and Watch returns controllable
// handles the test drives. Watch's closed channel signals the source to
// reconnect; cancelling the context closes the channel as well.
type fakeReader struct {
	mu       sync.Mutex
	getCalls int
	gets     []getResult
	watches  []*watchHandle
}

func (r *fakeReader) GetSettings(ctx context.Context) (map[string]*structpb.Value, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.getCalls++
	idx := r.getCalls - 1
	if idx >= len(r.gets) {
		idx = len(r.gets) - 1
	}
	res := r.gets[idx]
	if res.err != nil {
		return nil, res.err
	}
	return res.settings, nil
}

func (r *fakeReader) Watch(ctx context.Context) <-chan map[string]*structpb.Value {
	r.mu.Lock()
	h := &watchHandle{ch: make(chan map[string]*structpb.Value, 8)}
	r.watches = append(r.watches, h)
	r.mu.Unlock()

	go func() {
		<-ctx.Done()
		h.close()
	}()
	return h.ch
}

func (r *fakeReader) getCallCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.getCalls
}

func (r *fakeReader) watch(i int) *watchHandle {
	r.mu.Lock()
	defer r.mu.Unlock()
	if i >= len(r.watches) {
		return nil
	}
	return r.watches[i]
}

func startSource(t *testing.T, reader SettingsReader, live *Live) (context.CancelFunc, chan error) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- NewSource(reader, live).Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, ctx.Err())
		case <-time.After(2 * time.Second):
			t.Errorf("source did not return after cancel")
		}
	})
	return cancel, done
}

func eventuallyQueues(t *testing.T, live *Live, want []string) {
	t.Helper()
	require.Eventually(t, func() bool {
		got := queueIDs(live.Current())
		if len(got) != len(want) {
			return false
		}
		for i, id := range got {
			if id != want[i] {
				return false
			}
		}
		return true
	}, 3*time.Second, 5*time.Millisecond, "live registry does not converge to %v", want)
}

func invalidSnapshot(t *testing.T) map[string]*structpb.Value {
	t.Helper()
	value, err := structpb.NewValue([]any{
		map[string]any{
			FieldQueueID: "broken",
			FieldTeams: []any{
				map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)},
				map[string]any{FieldTeamLabel: "red", FieldTeamSize: float64(2)}, // duplicate label
			},
		},
	})
	require.NoError(t, err)
	return map[string]*structpb.Value{SettingsKey: value}
}

func TestSource_InitialGetApplied(t *testing.T) {
	live := NewLive()
	reader := &fakeReader{gets: []getResult{{
		settings: snapshot(t, defaultQueue("ranked"), defaultQueue(DefaultQueueID)),
	}}}

	startSource(t, reader, live)
	eventuallyQueues(t, live, []string{"ranked", DefaultQueueID})
}

func TestSource_RetriesTransientGetFailure(t *testing.T) {
	live := NewLive()
	reader := &fakeReader{gets: []getResult{
		{err: fmt.Errorf("settings unreachable")},
		{settings: snapshot(t, defaultQueue("ranked"))},
	}}

	startSource(t, reader, live)
	eventuallyQueues(t, live, []string{"ranked"})
	assert.GreaterOrEqual(t, reader.getCallCount(), 2)
}

func TestSource_RetriesInvalidInitialFetch(t *testing.T) {
	live := NewLive()
	reader := &fakeReader{gets: []getResult{
		{settings: invalidSnapshot(t)},
		{settings: snapshot(t, defaultQueue("ranked"))},
	}}

	startSource(t, reader, live)
	eventuallyQueues(t, live, []string{"ranked"})
	assert.GreaterOrEqual(t, reader.getCallCount(), 2)
}

func TestSource_WatchUpdateApplied(t *testing.T) {
	live := NewLive()
	reader := &fakeReader{gets: []getResult{{
		settings: snapshot(t, defaultQueue("initial")),
	}}}

	startSource(t, reader, live)
	eventuallyQueues(t, live, []string{"initial"})

	require.Eventually(t, func() bool { return reader.watch(0) != nil }, 3*time.Second, 5*time.Millisecond)

	// A valid update over the live stream is applied.
	reader.watch(0).send(snapshot(t, defaultQueue("updated"), defaultQueue(DefaultQueueID)))
	eventuallyQueues(t, live, []string{"updated", DefaultQueueID})
}

func TestSource_ReconnectsAfterBreak(t *testing.T) {
	live := NewLive()
	reader := &fakeReader{gets: []getResult{{
		settings: snapshot(t, defaultQueue("initial")),
	}}}

	startSource(t, reader, live)
	eventuallyQueues(t, live, []string{"initial"})

	require.Eventually(t, func() bool { return reader.watch(0) != nil }, 3*time.Second, 5*time.Millisecond)
	reader.watch(0).send(snapshot(t, defaultQueue("over-stream")))
	eventuallyQueues(t, live, []string{"over-stream"})

	// A break: the stream ends without a cancellation. The source reconnects,
	// and the fresh full state converges.
	reader.watch(0).close()
	require.Eventually(t, func() bool { return reader.watch(1) != nil }, 3*time.Second, 5*time.Millisecond)

	// The fresh watch carries the full state; changes during the break are in it.
	reader.watch(1).send(snapshot(t, defaultQueue("after-break")))
	eventuallyQueues(t, live, []string{"after-break"})
}

func TestSource_InvalidWatchUpdateRetainsLastGood(t *testing.T) {
	live := NewLive()
	reader := &fakeReader{gets: []getResult{{
		settings: snapshot(t, defaultQueue("last-good")),
	}}}

	startSource(t, reader, live)
	eventuallyQueues(t, live, []string{"last-good"})

	require.Eventually(t, func() bool { return reader.watch(0) != nil }, 3*time.Second, 5*time.Millisecond)

	// An invalid update is rejected: last-good is retained.
	reader.watch(0).send(invalidSnapshot(t))
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, []string{"last-good"}, queueIDs(live.Current()))

	// A subsequent valid update is applied.
	reader.watch(0).send(snapshot(t, defaultQueue("updated")))
	eventuallyQueues(t, live, []string{"updated"})
}

func TestSource_CancellationDuringBootRetry(t *testing.T) {
	live := NewLive()
	reader := &fakeReader{gets: []getResult{
		{err: fmt.Errorf("settings unreachable")},
	}}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- NewSource(reader, live).Run(ctx)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("source did not return after cancellation")
	}
}
