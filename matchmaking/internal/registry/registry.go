// Package registry holds the typed matchmaking queue registry: the set of
// configured queues — teams, endpoints, and retry/leaver/concurrency knobs —
// that lives in the settings service's dynamic data under a single `queues`
// list key (design D1) and is applied live by the supervisor.
//
// Every application parses and validates the registry wholesale: an update
// that fails validation is rejected in favor of the last-good registry, with
// the error surfaced for logging and metrics (design D6). A bad admin write
// cannot take matchmaking down, and a partial-registry state cannot exist.
package registry

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
)

// SettingsKey is the settings key carrying the queue registry: a list of
// queue objects. The list is stored as a single value, so one settings write
// atomically replaces the whole registry — add, edit, and retire are one
// write (design D1).
const SettingsKey = "queues"

// DefaultQueueID is the queue an enrollment with an empty queue identifier
// lands on (design D10). Deployment seeds its configuration; the registry
// itself does not synthesize a queue.
const DefaultQueueID = "default"

// Field names of a queue object and its teams. Matchmaking owns the queue
// schema; the settings service stores the value opaquely (design D1).
const (
	FieldQueueID              = "queue_id"
	FieldTeams                = "teams"
	FieldTeamLabel            = "label"
	FieldTeamSize             = "size"
	FieldExternalMatchmaking  = "external_matchmaking_addr"
	FieldAllocatorAddr        = "allocator_addr"
	FieldPlayerRetryCap       = "player_retry_cap"
	FieldAllocationRetryCap   = "allocation_retry_cap"
	FieldLeaverTimeout        = "leaver_timeout"
	FieldLeaverPatchiness     = "leaver_patchiness"
	FieldWorkerConcurrency    = "worker_concurrency"
	FieldAllocatorConcurrency = "allocator_concurrency"
)

// Defaults applied when a queue object omits a knob (absent or zero). They
// mirror the pre-change static configuration and code constants so a seeded
// registry behaves exactly like today's fleet (designs D10/D11).
const (
	DefaultPlayerRetryCap     = int32(3) // worker defaultMaxRetries
	DefaultAllocationRetryCap = int32(3) // allocator defaultAllocationRetries
	DefaultConcurrency        = int32(1) // one decision / allocation in flight
	DefaultLeaverTimeout      = 30 * time.Second
	DefaultLeaverPatchiness   = 5 * time.Second
)

// Team is one configured team of a queue. Players seat on a team until its
// size is reached; a match is complete when every team is full (design D8).
type Team struct {
	Label string
	Size  int32
}

// Queue is the typed configuration of one matchmaking queue.
type Queue struct {
	QueueID string
	Teams   []Team
	// ExternalMatchmakingAddr is the external matchmaking service the queue's
	// worker submits players to through the decider seam. Empty means the seam
	// is disabled and only the local strategy runs.
	ExternalMatchmakingAddr string
	// AllocatorAddr is the external server allocation service completed
	// matches are allocated through. Empty disables allocation: matches
	// publish without a server.
	AllocatorAddr        string
	PlayerRetryCap       int32
	AllocationRetryCap   int32
	LeaverTimeout        time.Duration
	LeaverPatchiness     time.Duration
	WorkerConcurrency    int32
	AllocatorConcurrency int32
}

// MatchSize is the number of players a complete match on this queue needs:
// every team full, so the sum of the team sizes. Match size is not a knob —
// it derives from the team composition (design D8).
func (q Queue) MatchSize() int32 {
	var total int32
	for _, team := range q.Teams {
		total += team.Size
	}
	return total
}

// queueIDPattern matches queue ids that are safe as NATS subject tokens,
// stream-name components, and durable-consumer names: queue ids become
// matchmaking.players.{queue_id} subjects, per-queue stream names, and
// allocator-{queue_id} consumer names (design D7).
var queueIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Registry is a validated set of queue configurations keyed by queue id,
// preserving the registry order of the settings list so reconciliation and
// startup iterate deterministically.
type Registry struct {
	queues map[string]Queue
	order  []string
}

// NewRegistry builds a registry from queue configurations, preserving the
// given order. Queue ids must be non-empty, unique, and NATS-safe; the
// per-queue schema itself is validated at parse time.
func NewRegistry(queues []Queue) (*Registry, error) {
	registry := &Registry{
		queues: make(map[string]Queue, len(queues)),
		order:  make([]string, 0, len(queues)),
	}

	for _, queue := range queues {
		if queue.QueueID == "" {
			return nil, errors.New("queue id must not be empty")
		}
		if !queueIDPattern.MatchString(queue.QueueID) {
			return nil, fmt.Errorf("queue %q: invalid queue id: only letters, digits, '-' and '_' are allowed (queue ids become NATS subject and stream tokens)", queue.QueueID)
		}
		if _, exists := registry.queues[queue.QueueID]; exists {
			return nil, fmt.Errorf("duplicate queue id %q", queue.QueueID)
		}

		registry.queues[queue.QueueID] = queue
		registry.order = append(registry.order, queue.QueueID)
	}

	return registry, nil
}

// Get returns the configuration for a queue id.
func (r *Registry) Get(queueID string) (Queue, bool) {
	queue, ok := r.queues[queueID]
	return queue, ok
}

// Has reports whether a queue id is configured.
func (r *Registry) Has(queueID string) bool {
	_, ok := r.queues[queueID]
	return ok
}

// Queues returns the configurations in registry order — the order of the
// settings list.
func (r *Registry) Queues() []Queue {
	queues := make([]Queue, 0, len(r.order))
	for _, id := range r.order {
		queues = append(queues, r.queues[id])
	}
	return queues
}

// Len is the number of configured queues.
func (r *Registry) Len() int { return len(r.queues) }

// ParseRegistry parses and validates the queue registry from a settings
// snapshot: the `queues` key must carry a list of queue objects. The parse
// fails wholesale on the first invalid queue — a partial registry is never
// produced (design D6).
func ParseRegistry(settings map[string]*structpb.Value) (*Registry, error) {
	value, ok := settings[SettingsKey]
	if !ok || isNull(value) {
		return nil, fmt.Errorf("settings %q is missing", SettingsKey)
	}

	list := value.GetListValue()
	if list == nil {
		return nil, fmt.Errorf("settings %q must be a list of queue objects, got %s", SettingsKey, describeKind(value))
	}

	queues := make([]Queue, 0, len(list.GetValues()))
	for i, item := range list.GetValues() {
		queue, err := parseQueue(item)
		if err != nil {
			return nil, fmt.Errorf("queues[%d]: %w", i, err)
		}
		queues = append(queues, queue)
	}

	return NewRegistry(queues)
}

// parseQueue validates one queue object and produces its typed configuration.
func parseQueue(value *structpb.Value) (Queue, error) {
	object := value.GetStructValue()
	if object == nil {
		return Queue{}, fmt.Errorf("queue entry must be an object, got %s", describeKind(value))
	}

	queueID, err := requiredString(object, FieldQueueID)
	if err != nil {
		return Queue{}, err
	}

	teams, err := parseTeams(object)
	if err != nil {
		return Queue{}, err
	}

	externalAddr, err := optionalString(object, FieldExternalMatchmaking)
	if err != nil {
		return Queue{}, err
	}

	allocatorAddr, err := optionalString(object, FieldAllocatorAddr)
	if err != nil {
		return Queue{}, err
	}

	playerRetryCap, err := optionalCount(object, FieldPlayerRetryCap, DefaultPlayerRetryCap)
	if err != nil {
		return Queue{}, err
	}

	allocationRetryCap, err := optionalCount(object, FieldAllocationRetryCap, DefaultAllocationRetryCap)
	if err != nil {
		return Queue{}, err
	}

	workerConcurrency, err := optionalCount(object, FieldWorkerConcurrency, DefaultConcurrency)
	if err != nil {
		return Queue{}, err
	}

	allocatorConcurrency, err := optionalCount(object, FieldAllocatorConcurrency, DefaultConcurrency)
	if err != nil {
		return Queue{}, err
	}

	leaverTimeout, err := optionalDuration(object, FieldLeaverTimeout, DefaultLeaverTimeout)
	if err != nil {
		return Queue{}, err
	}

	leaverPatchiness, err := optionalDuration(object, FieldLeaverPatchiness, DefaultLeaverPatchiness)
	if err != nil {
		return Queue{}, err
	}

	return Queue{
		QueueID:                 queueID,
		Teams:                   teams,
		ExternalMatchmakingAddr: externalAddr,
		AllocatorAddr:           allocatorAddr,
		PlayerRetryCap:          playerRetryCap,
		AllocationRetryCap:      allocationRetryCap,
		LeaverTimeout:           leaverTimeout,
		LeaverPatchiness:        leaverPatchiness,
		WorkerConcurrency:       workerConcurrency,
		AllocatorConcurrency:    allocatorConcurrency,
	}, nil
}

// parseTeams validates the queue's teams: a non-empty list of objects with
// unique, non-empty labels and positive sizes.
func parseTeams(object *structpb.Struct) ([]Team, error) {
	value, ok := object.Fields[FieldTeams]
	if !ok || isNull(value) {
		return nil, fmt.Errorf("%s is required", FieldTeams)
	}

	list := value.GetListValue()
	if list == nil {
		return nil, fmt.Errorf("%s must be a list of teams, got %s", FieldTeams, describeKind(value))
	}

	teams := make([]Team, 0, len(list.GetValues()))
	seen := make(map[string]struct{}, len(list.GetValues()))

	for i, item := range list.GetValues() {
		teamObject := item.GetStructValue()
		if teamObject == nil {
			return nil, fmt.Errorf("teams[%d] must be an object with %q and %q", i, FieldTeamLabel, FieldTeamSize)
		}

		label, err := requiredString(teamObject, FieldTeamLabel)
		if err != nil {
			return nil, fmt.Errorf("teams[%d]: %w", i, err)
		}
		if _, duplicate := seen[label]; duplicate {
			return nil, fmt.Errorf("teams[%d]: duplicate team label %q", i, label)
		}
		seen[label] = struct{}{}

		size, err := requiredNumber(teamObject, FieldTeamSize)
		if err != nil {
			return nil, fmt.Errorf("teams[%d]: %w", i, err)
		}
		if size <= 0 {
			return nil, fmt.Errorf("teams[%d]: size must be positive", i)
		}

		teams = append(teams, Team{Label: label, Size: int32(size)})
	}

	if len(teams) == 0 {
		return nil, errors.New("a queue must configure at least one team: a match completes only when every team is full")
	}

	return teams, nil
}

// Live holds the currently applied registry with last-good semantics: an
// update that fails to parse or validate is rejected in favor of the retained
// registry, and the error is returned to the caller for logging and metrics
// (design D6). It starts empty — zero queues — until the first successful
// application, so an unreachable settings service at boot leaves the
// supervisor running no queues rather than a silent fallback queue.
type Live struct {
	mu      sync.RWMutex
	current *Registry
	// changed signals registry updates: a coalescing channel (buffer 1) that
	// receives a value after every successful Apply, so a watcher — the
	// supervisor, reconciling workers against the registry (design D5) —
	// converges on the newest state without polling. A signal already pending
	// means a reconcile is due and will read the full current registry anyway
	// (every settings event carries the full state, design D2), so coalescing
	// loses nothing.
	changed chan struct{}
}

// NewLive returns a Live holding an empty registry.
func NewLive() *Live {
	// An empty queue list is always a valid registry; the error branch is
	// unreachable.
	current, err := NewRegistry(nil)
	if err != nil {
		panic("registry: empty registry rejected: " + err.Error())
	}
	return &Live{current: current, changed: make(chan struct{}, 1)}
}

// Changed returns the registry-update signal channel: it receives a value
// (coalesced) after every successful Apply, so a watcher converges on the
// newest registry. The channel is never closed: Live lives for the process's
// lifetime and watchers exit on their own contexts.
func (l *Live) Changed() <-chan struct{} {
	return l.changed
}

// Apply parses and validates the `queues` key of a settings snapshot and
// replaces the held registry on success. On failure the retained registry is
// untouched and the error describes why the update was rejected.
func (l *Live) Apply(settings map[string]*structpb.Value) error {
	next, err := ParseRegistry(settings)
	if err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.current = next
	// Signal watchers: non-blocking and coalescing — a pending signal already
	// guarantees a reconcile that reads the full current registry.
	select {
	case l.changed <- struct{}{}:
	default:
	}
	return nil
}

// Current returns the currently applied registry — never nil.
func (l *Live) Current() *Registry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.current
}

// Has reports whether a queue id is configured in the currently applied
// registry.
func (l *Live) Has(queueID string) bool {
	return l.Current().Has(queueID)
}

// requiredString reads a required non-empty string field.
func requiredString(object *structpb.Struct, key string) (string, error) {
	value, ok := object.Fields[key]
	if !ok || isNull(value) {
		return "", fmt.Errorf("%s is required", key)
	}

	stringValue, ok := value.GetKind().(*structpb.Value_StringValue)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	if stringValue.StringValue == "" {
		return "", fmt.Errorf("%s must not be empty", key)
	}
	return stringValue.StringValue, nil
}

// optionalString reads an optional string field; absent or null yields "".
func optionalString(object *structpb.Struct, key string) (string, error) {
	value, ok := object.Fields[key]
	if !ok || isNull(value) {
		return "", nil
	}

	stringValue, ok := value.GetKind().(*structpb.Value_StringValue)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return stringValue.StringValue, nil
}

// requiredNumber reads a required whole-number field within int32 range.
func requiredNumber(object *structpb.Struct, key string) (float64, error) {
	value, ok := object.Fields[key]
	if !ok || isNull(value) {
		return 0, fmt.Errorf("%s is required", key)
	}

	numberValue, ok := value.GetKind().(*structpb.Value_NumberValue)
	if !ok {
		return 0, fmt.Errorf("%s must be a number", key)
	}
	return validatedNumber(numberValue.NumberValue, key)
}

// optionalCount reads an optional whole-number knob: absent or null (or
// zero) selects the default, mirroring the worker's MaxRetries semantics;
// a negative value is invalid.
func optionalCount(object *structpb.Struct, key string, def int32) (int32, error) {
	value, ok := object.Fields[key]
	if !ok || isNull(value) {
		return def, nil
	}

	numberValue, ok := value.GetKind().(*structpb.Value_NumberValue)
	if !ok {
		return 0, fmt.Errorf("%s must be a number", key)
	}

	number, err := validatedNumber(numberValue.NumberValue, key)
	if err != nil {
		return 0, err
	}
	if number < 0 {
		return 0, fmt.Errorf("%s must not be negative", key)
	}
	if number == 0 {
		return def, nil
	}
	return int32(number), nil
}

// validatedNumber rejects non-whole numbers and values outside int32 range.
func validatedNumber(number float64, key string) (float64, error) {
	if number != math.Trunc(number) || number < math.MinInt32 || number > math.MaxInt32 {
		return 0, fmt.Errorf("%s must be a whole number in int32 range", key)
	}
	return number, nil
}

// optionalDuration reads an optional duration-string knob; absent or null
// selects the default. Unlike the static-config pipeline, a malformed or
// negative duration is a validation failure, not a silent fallback (design
// D6): a bad admin write is rejected loudly.
func optionalDuration(object *structpb.Struct, key string, def time.Duration) (time.Duration, error) {
	value, ok := object.Fields[key]
	if !ok || isNull(value) {
		return def, nil
	}

	stringValue, ok := value.GetKind().(*structpb.Value_StringValue)
	if !ok {
		return 0, fmt.Errorf("%s must be a duration string", key)
	}

	duration, err := time.ParseDuration(stringValue.StringValue)
	if err != nil {
		return 0, fmt.Errorf("%s is not a valid duration: %w", key, err)
	}
	if duration < 0 {
		return 0, fmt.Errorf("%s must not be negative", key)
	}
	return duration, nil
}

// isNull reports whether a settings value is JSON null.
func isNull(value *structpb.Value) bool {
	_, isNull := value.GetKind().(*structpb.Value_NullValue)
	return isNull
}

// describeKind names a settings value's kind for error messages.
func describeKind(value *structpb.Value) string {
	switch value.GetKind().(type) {
	case nil:
		return "null"
	case *structpb.Value_NullValue:
		return "null"
	case *structpb.Value_StringValue:
		return "string"
	case *structpb.Value_NumberValue:
		return "number"
	case *structpb.Value_BoolValue:
		return "boolean"
	case *structpb.Value_ListValue:
		return "list"
	case *structpb.Value_StructValue:
		return "object"
	default:
		return fmt.Sprintf("%T", value.GetKind())
	}
}
