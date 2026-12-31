package external

import (
	"sync"

	"github.com/google/uuid"
	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
)

// PoolMatchmaker is the shared decision core used by the reference external
// implementation and every fleet instance: it seats players into open matches
// up to match_size and opens a new match when none has room. The benchmark
// harness and the reference server share one policy so the measured behavior
// comes from the transport pattern, not from different matchmakers.
//
// The core's pool view comes from the snapshots pushed over the sync stream
// and may be stale; Bricks validates every proposal it accepts. The core
// additionally tracks the matches it proposed so it does not lose track of
// seats between confirmations. Match ids are uuids, so identifiers never
// collide across instances and every instance can reference any match in the
// common pool.
type PoolMatchmaker struct {
	matchSize int

	// mu guards the open-match registry below.
	mu sync.Mutex
	// open maps match id -> seated player ids in seat order. It holds both
	// matches Bricks confirmed through a pool snapshot and matches the core
	// proposed but Bricks has not confirmed yet.
	open map[string][]string
}

// NewPoolMatchmaker creates a decision core that seats up to matchSize
// players per match. Values below 1 are treated as 1.
func NewPoolMatchmaker(matchSize int) *PoolMatchmaker {
	if matchSize < 1 {
		matchSize = 1
	}
	return &PoolMatchmaker{
		matchSize: matchSize,
		open:      make(map[string][]string),
	}
}

// Decide resolves a match for the player against the pool snapshot and
// returns the delta proposal the instant the decision is made: the player is
// seated into the fullest open match that has room (compact fill keeps
// matches dense and the number of open matches low), or a new match is opened
// when none has room.
func (p *PoolMatchmaker) Decide(player *externalv1.PlayerInfo, pool *externalv1.MatchPool) (*externalv1.ProposedMatchUpdate, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Merge the pool snapshot into the registry so matches Bricks holds that
	// the core has not seen yet become fill candidates. A match already known
	// keeps the core's seat count — a superset of the snapshot's (confirmed
	// seats plus pending proposals) — unless the pool holds more players in
	// the match than the core: seatings by other matchmaker instances the
	// core has not seen yet. In that case the pool's roster wins and the core
	// converges with the common pool instead of proposing to fill a match
	// that is already full.
	for _, m := range pool.GetMatches() {
		id := m.GetMatchId()
		if seated, ok := p.open[id]; ok {
			if len(m.GetPlayers()) > len(seated) {
				ids := make([]string, 0, len(m.GetPlayers()))
				for _, player := range m.GetPlayers() {
					ids = append(ids, player.GetId())
				}
				p.open[id] = ids
			}
			continue
		}
		if len(m.GetPlayers()) >= p.matchSize {
			// Full matches can never be filled again; do not adopt them into
			// the registry so it stays bounded by open work.
			continue
		}
		ids := make([]string, 0, len(m.GetPlayers()))
		for _, seated := range m.GetPlayers() {
			ids = append(ids, seated.GetId())
		}
		p.open[id] = ids
	}

	// Compact fill: the fullest open match with room; ties break on match id
	// for determinism. When none has room, open a new match under a globally
	// unique identifier (uuids never collide across instances).
	matchID := ""
	bestSeats := -1
	for id, seated := range p.open {
		seats := len(seated)
		if seats >= p.matchSize {
			continue
		}
		if seats > bestSeats || (seats == bestSeats && id < matchID) {
			bestSeats = seats
			matchID = id
		}
	}
	if matchID == "" {
		matchID = uuid.New().String()
	}

	p.open[matchID] = append(p.open[matchID], player.GetId())

	return &externalv1.ProposedMatchUpdate{
		MatchId: matchID,
		Placements: []*externalv1.PlayerPlacement{
			// TODO(multi-queue): the core does not know the queue's teams
			// yet; placements carry an empty team label until team-aware
			// placement lands (pool occupancy carries per-team seats).
			{PlayerId: player.GetId()},
		},
	}, nil
}
