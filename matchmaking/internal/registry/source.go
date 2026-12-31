package registry

import (
	"context"
	"log/slog"
	"time"

	settingsv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/settings"
	"github.com/purplepudding/bricks/lib/clients/settingscli"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/protobuf/types/known/structpb"
)

// Backoff for the source's healing attempts — the boot-time initial fetch and
// watch reconnections: each attempt waits out the backoff before retrying,
// doubling it up to maxSourceBackoff; a healthy watch resets it. The
// last-good registry keeps running throughout, and every settings event
// carries the full state, so backoff timing cannot corrupt the registry.
const (
	initialSourceBackoff = 100 * time.Millisecond
	maxSourceBackoff     = 2 * time.Second
)

// observabilityScope is the OTel instrumentation scope for the registry
// source's metrics. With no provider installed (export disabled), the
// instrument is a no-op and the recording path costs nothing.
const observabilityScope = "matchmaking"

// SettingsReader is the settings access the registry source needs: a
// one-shot read of the service's settings map and a change-watch channel.
// The watch channel carries the full settings map on every event — the full
// current state on connect — and closes when the stream ends or ctx is
// cancelled; re-establishing it is the source's job (the client does not
// reconnect on its own).
type SettingsReader interface {
	// GetSettings returns the service's current settings map.
	GetSettings(ctx context.Context) (map[string]*structpb.Value, error)
	// Watch returns a channel of settings snapshots for the service.
	Watch(ctx context.Context) <-chan map[string]*structpb.Value
}

// ClientReader adapts a settings client to a SettingsReader for one service:
// GetSettings reads the service's settings, Watch streams its change events.
type ClientReader struct {
	cli     *settingscli.Client
	service string
}

// NewClientReader builds a SettingsReader over cli for the given settings
// service.
func NewClientReader(cli *settingscli.Client, service string) *ClientReader {
	return &ClientReader{cli: cli, service: service}
}

// GetSettings implements SettingsReader.
func (r *ClientReader) GetSettings(ctx context.Context) (map[string]*structpb.Value, error) {
	resp, err := r.cli.ServiceSettingsClient.GetServiceSettings(ctx, &settingsv1.GetServiceSettingsRequest{Service: r.service})
	if err != nil {
		return nil, err
	}
	return resp.GetSettings(), nil
}

// Watch implements SettingsReader.
func (r *ClientReader) Watch(ctx context.Context) <-chan map[string]*structpb.Value {
	return r.cli.Watch(ctx, r.service)
}

// Source keeps the live queue registry converged on the settings service
// (designs D2/D5/D6): an initial Get at boot, then the watch stream's
// snapshots applied one by one. When settings is unreachable — at boot or
// after a stream break — both the initial fetch and the watch re-establish
// with backoff. The last-good registry keeps running meanwhile, and an
// invalid update is rejected in favor of it, logged, and counted: a bad
// admin write cannot take matchmaking down.
type Source struct {
	reader  SettingsReader
	live    *Live
	metrics sourceMetrics
}

// NewSource builds a source that converges live on the settings the reader
// serves.
func NewSource(reader SettingsReader, live *Live) *Source {
	return &Source{reader: reader, live: live, metrics: newSourceMetrics()}
}

// Run converges the live registry on settings until ctx is cancelled,
// returning the context's error.
//
// Boot: fetch the full settings and apply the registry. When settings is
// unreachable or the fetched registry is invalid, retry with backoff — the
// registry stays empty (zero queues) meanwhile, a loud failure rather than a
// silent fallback queue (design D5).
//
// Steady state: apply each watch snapshot — every event carries the full
// state, so a reconnecting watcher converges without diff bookkeeping. When
// the watch stream breaks, re-establish with backoff; changes made during
// the break arrive in the fresh full state.
func (s *Source) Run(ctx context.Context) error {
	backoff := initialSourceBackoff

	// Boot: the initial fetch until a valid registry is applied.
	for {
		settings, err := s.reader.GetSettings(ctx)
		if err != nil {
			slog.Error("registry source: settings fetch failed; will retry", "err", err, "backoff", backoff)
		} else if err := s.applySnapshot(ctx, settings); err == nil {
			break
		} else {
			slog.Error("registry source: fetched registry invalid; will retry", "err", err, "backoff", backoff)
		}

		if err := s.waitBackoff(ctx, backoff); err != nil {
			return err
		}
		if backoff < maxSourceBackoff {
			backoff *= 2
		}
	}

	// Steady state: the watch. Every event carries the full state; a broken
	// stream re-establishes with backoff, and a healthy watch resets it.
	for {
		watch := s.reader.Watch(ctx)
		for snapshot := range watch {
			s.applySnapshot(ctx, snapshot)
			backoff = initialSourceBackoff
		}

		// The stream ended: a break, or a cancellation. A cancellation ends
		// Run; a break heals with backoff.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.Warn("registry source: settings watch ended; will reconnect", "backoff", backoff)

		if err := s.waitBackoff(ctx, backoff); err != nil {
			return err
		}
		if backoff < maxSourceBackoff {
			backoff *= 2
		}
	}
}

// applySnapshot applies a settings snapshot to the live registry. An invalid
// update is rejected in favor of the last-good registry, logged, and counted
// (design D6).
func (s *Source) applySnapshot(ctx context.Context, settings map[string]*structpb.Value) error {
	if err := s.live.Apply(settings); err != nil {
		s.metrics.rejected.Add(ctx, 1)
		slog.Error("registry source: queue registry update rejected; retaining last-good", "err", err)
		return err
	}
	return nil
}

// waitBackoff waits for d or until ctx is cancelled, returning the context's
// error when cancelled.
func (s *Source) waitBackoff(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// sourceMetrics holds the OTel instruments the source records: queue
// registry updates rejected as invalid — the last-good registry is retained
// (design D6).
type sourceMetrics struct {
	rejected metric.Int64Counter // bricks.matchmaking.registry.rejected
}

// newSourceMetrics registers the source's instruments on the global meter.
// With no provider installed the instrument is a no-op.
func newSourceMetrics() sourceMetrics {
	m := otel.Meter(observabilityScope)
	c, err := m.Int64Counter("bricks.matchmaking.registry.rejected",
		metric.WithDescription("Queue registry updates rejected as invalid; the last-good registry is retained."))
	if err != nil {
		// Instrument creation fails only on an invalid name — a programming
		// bug — so the instrument degrades to a no-op rather than crashing.
		slog.Error("registering counter failed; degrading to no-op", "name", "bricks.matchmaking.registry.rejected", "err", err)
		c, _ = metricnoop.NewMeterProvider().Meter(observabilityScope).Int64Counter("bricks.matchmaking.registry.rejected")
	}
	return sourceMetrics{rejected: c}
}
