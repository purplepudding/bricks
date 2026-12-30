package settings

import (
	"maps"
	"slices"
	"sync"

	"google.golang.org/protobuf/types/known/structpb"
)

// eventBuffer is the depth of a subscription's event channel. Every event
// carries the full settings state, so a subscription that falls behind can
// have its oldest pending event dropped without losing information: the
// newest snapshot supersedes any dropped one.
const eventBuffer = 8

// ChangeNotifier fans out full settings snapshots to in-process watchers of
// a service's settings (design D3). The settings service runs single-replica,
// so an in-process fan-out is sufficient; a multi-replica deployment would
// need a bus-backed notifier instead.
//
// Events carry full snapshots, never deltas: watchers converge on the latest
// state without diff or resume bookkeeping, and Notify may drop stale events
// for slow watchers.
type ChangeNotifier struct {
	mu          sync.Mutex
	subscribers map[string][]*Subscription
}

// NewChangeNotifier builds an empty notifier.
func NewChangeNotifier() *ChangeNotifier {
	return &ChangeNotifier{subscribers: make(map[string][]*Subscription)}
}

// Subscribe registers a watcher for the service's settings changes. The
// caller owns the subscription and must Close it when done; closing twice
// is safe.
func (n *ChangeNotifier) Subscribe(service string) *Subscription {
	sub := &Subscription{
		notifier: n,
		service:  service,
		events:   make(chan map[string]*structpb.Value, eventBuffer),
	}

	n.mu.Lock()
	n.subscribers[service] = append(n.subscribers[service], sub)
	n.mu.Unlock()

	return sub
}

// Notify delivers a full settings snapshot to every current watcher of the
// service. Delivery never blocks the caller: a watcher whose channel is full
// has its oldest pending event dropped in favor of the new snapshot. The
// snapshot is treated as read-only by watchers.
func (n *ChangeNotifier) Notify(service string, settings map[string]*structpb.Value) {
	n.mu.Lock()
	subs := slices.Clone(n.subscribers[service])
	n.mu.Unlock()

	snapshot := maps.Clone(settings)
	for _, sub := range subs {
		sub.deliver(snapshot)
	}
}

// Subscription is a registered watcher, created by ChangeNotifier.Subscribe
// and closed by the caller.
type Subscription struct {
	notifier *ChangeNotifier
	service  string
	events   chan map[string]*structpb.Value

	// mu serializes snapshot delivery per subscription. A watcher seeding
	// its connect state holds mu across the state read, so a change
	// landing during the read cannot have its notification delivered ahead
	// of the (possibly stale) seed — the watcher never observes a stale
	// state after a fresh one.
	mu sync.Mutex

	closeOnce sync.Once
}

// Events returns the channel carrying full settings snapshots. The channel
// is never closed: watchers exit when their context is done, and Close
// unregisters the subscription.
func (s *Subscription) Events() <-chan map[string]*structpb.Value {
	return s.events
}

// Close unregisters the subscription. It is idempotent and safe to call
// concurrently with Notify.
func (s *Subscription) Close() {
	s.closeOnce.Do(func() {
		s.notifier.mu.Lock()
		defer s.notifier.mu.Unlock()

		subs := s.notifier.subscribers[s.service]
		for i, sub := range subs {
			if sub == s {
				subs = slices.Delete(subs, i, i+1)
				break
			}
		}
		if len(subs) == 0 {
			delete(s.notifier.subscribers, s.service)
		} else {
			s.notifier.subscribers[s.service] = subs
		}
	})
}

// deliver hands a snapshot to the subscription, dropping the oldest pending
// event when the channel is full. Snapshots are full state, so dropping a
// stale event is information-free: the watcher converges on the newest one.
func (s *Subscription) deliver(snapshot map[string]*structpb.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sendLocked(snapshot)
}

// sendLocked writes a snapshot into the subscription's channel; the caller
// must hold s.mu.
func (s *Subscription) sendLocked(snapshot map[string]*structpb.Value) {
	select {
	case s.events <- snapshot:
	default:
		select {
		case <-s.events:
		default:
		}
		select {
		case s.events <- snapshot:
		default:
		}
	}
}
