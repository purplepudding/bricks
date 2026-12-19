package worker

import (
	"context"
	"fmt"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// MatchDecider is the seam through which the worker delegates match
// resolution. A decider receives the dequeued player and the current open
// match pool and returns a proposed match update; the worker validates the
// proposal against match configuration (the guardrail) before accepting it.
//
// The seam is initially shaped for per-player resolution (the A1/A2 wire
// shape). Implementations MUST return the proposal the instant the decision
// is made — the immediacy obligation documented in the external contract.
type MatchDecider interface {
	// Decide resolves a match for the player against the open match pool and
	// returns the proposed update. A nil proposal with a nil error means no
	// decision was made; the player is re-enqueued.
	Decide(ctx context.Context, player core.Player, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error)
}

// LocalStubDecider is the local match-resolution strategy used when no
// external service is configured. It preserves the worker's original
// behavior: every player is seated into a new match immediately (the empty
// match id asks the worker to create a new match).
type LocalStubDecider struct{}

// Decide seats the player into a new match.
func (LocalStubDecider) Decide(_ context.Context, player core.Player, _ *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	return &externalv1.ProposedMatchUpdate{
		Placements: []*externalv1.PlayerPlacement{{PlayerId: player.ID}},
	}, nil
}

// playerInfo converts a core.Player into the external contract's read-only
// PlayerInfo payload. Player state is Bricks-internal and is not sent.
func playerInfo(p core.Player) *externalv1.PlayerInfo {
	return &externalv1.PlayerInfo{
		Id:             p.ID,
		Address:        p.Address,
		LatencyMs:      int32(p.Latency),
		Region:         p.Region,
		QueuedAtUnixMs: p.CreatedAt.UnixMilli(),
	}
}

// externalDecider resolves matches by calling an external service. It uses
// the A2 wire shape (unary submission with the pool piggybacked on every
// request), so each request carries a fresh pool snapshot by construction
// and no stream lifecycle is needed client-side.
type externalDecider struct {
	client externalv1.ExternalMatchmakingA2ServiceClient
}

// Decide submits the player and the current pool to the external service and
// returns the proposal it responds with.
func (d *externalDecider) Decide(ctx context.Context, player core.Player, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	resp, err := d.client.SubmitPlayerWithPool(ctx, &externalv1.SubmitPlayerWithPoolRequest{
		Player: playerInfo(player),
		Pool:   pool,
	})
	if err != nil {
		return nil, fmt.Errorf("external matchmaking call failed: %w", err)
	}
	return resp.GetUpdate(), nil
}

// NewDecider builds the worker's match decider from configuration. An empty
// external address disables the seam: the local strategy runs and the
// external service is never called. A non-empty address dials the external
// service over internal gRPC and returns a decider that submits players
// using the A2 wire shape.
func NewDecider(externalAddr string) (MatchDecider, error) {
	if externalAddr == "" {
		return LocalStubDecider{}, nil
	}
	cc, err := grpc.NewClient(externalAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("dial external matchmaking service %q: %w", externalAddr, err)
	}
	return &externalDecider{
		client: externalv1.NewExternalMatchmakingA2ServiceClient(cc),
	}, nil
}
