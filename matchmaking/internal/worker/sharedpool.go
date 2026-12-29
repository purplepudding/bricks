package worker

import (
	"sort"
	"sync"

	externalv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/external/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
)

// SharedMatchPool is a common pool of matches shared across matchmaker
// instances: the source of truth for open matches in fleet deployments.
// Match ids are uuids, so identifiers never collide across instances and
// every instance can reference any match in the pool.
//
// Seatings are arbitrated atomically (TryMerge): when instances X and Y both
// propose to fill the last seat of a match, the pool seats the first and
// rejects the second — the seat was claimed by another instance first — and
// the rejected player is returned to the matchmaking queue. Completed
// matches stay in the pool: instances' pool views may be stale, and a stale
// proposal must be able to see the match is full, otherwise it would open a
// fresh one-player match and strand the player.
type SharedMatchPool struct {
	// mu guards the match registry and version below.
	mu        sync.Mutex
	matchSize int
	version   uint64
	matches   map[string][]core.Player // match id -> seated players, seat order
}

// NewSharedMatchPool creates a common pool that seats up to matchSize
// players per match. Values below 1 are treated as 1.
func NewSharedMatchPool(matchSize int) *SharedMatchPool {
	if matchSize < 1 {
		matchSize = 1
	}
	return &SharedMatchPool{
		matchSize: matchSize,
		matches:   make(map[string][]core.Player),
	}
}

// TryMerge atomically checks capacity and seats the players into the match.
//
//   - An unknown match id opens the match with the given players (an
//     instance that found no room opened a new match).
//   - A known match seats the players only while the merged roster stays
//     within matchSize. A full match rejects every further seat: another
//     instance claimed the seat first, and the stale proposal's player
//     returns to the matchmaking queue (rejection reason "capacity").
//
// It returns the merged roster, whether the match just reached matchSize and
// should be published, and the rejection reason when the match cannot take
// the players. Players already seated in the match are not double-counted,
// and a merge that adds no seat never republishes a full match.
func (p *SharedMatchPool) TryMerge(matchID string, players []core.Player) ([]core.Player, bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	before := len(p.matches[matchID])
	roster := make([]core.Player, 0, before+len(players))
	index := make(map[string]int, before+len(players))
	add := func(player core.Player) {
		if _, dup := index[player.ID]; dup {
			return
		}
		index[player.ID] = len(roster)
		roster = append(roster, player)
	}
	for _, existing := range p.matches[matchID] {
		add(existing)
	}
	for _, player := range players {
		add(player)
	}

	if len(roster) > p.matchSize {
		return nil, false, reasonCapacity
	}

	p.matches[matchID] = roster
	p.version++
	return roster, len(roster) > before && len(roster) >= p.matchSize, ""
}

// OpenSeats returns the number of players seated in incomplete matches —
// players waiting for teammates that may never arrive. Completed (full)
// matches stay in the pool so stale proposals can see they are full, but they
// can take no further seats and are not counted. The benchmark harness uses
// this to report the stranded tail of a finite run.
func (p *SharedMatchPool) OpenSeats() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	seats := 0
	for _, players := range p.matches {
		if len(players) < p.matchSize {
			seats += len(players)
		}
	}
	return seats
}

// Snapshot builds the current pool view for matchmaker instances to decide
// against. Completed (full) matches stay in the pool so stale proposals can
// see they are full; the version advances on every accepted merge.
func (p *SharedMatchPool) Snapshot() *externalv1.MatchPool {
	p.mu.Lock()
	defer p.mu.Unlock()

	pool := &externalv1.MatchPool{Version: p.version}
	ids := make([]string, 0, len(p.matches))
	for id := range p.matches {
		ids = append(ids, id)
	}
	sort.Strings(ids) // deterministic pool ordering
	for _, id := range ids {
		players := p.matches[id]
		info := &externalv1.MatchInfo{
			MatchId:    id,
			PartyCount: int32(len(players)),
		}
		for _, player := range players {
			info.Players = append(info.Players, playerInfo(player))
		}
		pool.Matches = append(pool.Matches, info)
	}
	return pool
}
