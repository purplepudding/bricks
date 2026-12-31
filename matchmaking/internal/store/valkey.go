package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/purplepudding/bricks/lib/clients/valkeycli"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
)

var _ core.PlayerStore = (*ValkeyStore)(nil)

// ValkeyStore interface defines the operations for persisting player data in Valkey
type ValkeyStore struct {
	cli *valkeycli.Client
}

// New instantiates a ValkeyStore with the supplied Valkey client
func NewValkeyStore(cli *valkeycli.Client) *ValkeyStore {
	return &ValkeyStore{
		cli: cli,
	}
}

func (v *ValkeyStore) NextCandidate(ctx context.Context) (core.Player, error) {
	// Get the oldest player still in waiting state
	res := v.cli.Do(ctx, v.cli.B().
		FtSearch().
		Index("player_index").
		Query("@state:"+string(core.PlayerWaiting)).
		Sortby("created_at").Asc().
		Limit().OffsetNum(0, 1).
		Build(),
	)

	_, docs, err := res.AsFtSearch()
	if err != nil {
		return core.Player{}, err
	}
	if len(docs) == 0 {
		return core.Player{}, fmt.Errorf("no players waiting for a match")
	}

	return PlayerFromDoc(docs[0].Key, docs[0].Doc), nil
}

func (v *ValkeyStore) MatchWithParameters(ctx context.Context, player core.Player, parameters core.QueryParameters) (core.Match, error) {
	res := v.cli.Do(ctx, v.cli.B().
		FtSearch().
		Index("player_index").
		Query(""). //TODO write query from params
		Limit().OffsetNum(0, parameters.PlayerCount).
		Build(),
	)

	count, mc, err := res.AsFtSearch()
	if err != nil {
		return core.Match{}, err
	}

	if count > parameters.PlayerCount {
		//TODO register data with tracing
		return core.Match{}, nil
	}

	players := make([]core.Player, len(mc))
	for i, c := range mc {
		players[i] = PlayerFromDoc(c.Key, c.Doc)
	}

	// TODO update players states here (they're now matched, which should also trigger subscriptions to give data back)

	return core.Match{
		Teams:  []core.TeamSeats{{Players: players}}, //TODO work out how to key seats by team (multi-queue).
		Server: core.Server{Name: "todo"},
	}, nil
}

// playerKeyPrefix is the Valkey hash key prefix for player records.
const playerKeyPrefix = "player:"

// PlayerFromDoc converts an FT.SEARCH result document into a core.Player.
// The player ID is derived from the hash key ("player:{id}") and created_at
// is parsed from the stored Unix timestamp so leaver timeouts are accurate.
func PlayerFromDoc(key string, doc map[string]string) core.Player {
	player := core.Player{
		ID:      strings.TrimPrefix(key, playerKeyPrefix),
		Address: doc["address"],
		Region:  doc["region"],
	}
	if state, ok := doc["state"]; ok {
		player.State = core.PlayerState(state)
	} else {
		player.State = core.PlayerWaiting
	}
	if ts, err := strconv.ParseInt(doc["created_at"], 10, 64); err == nil {
		player.CreatedAt = time.Unix(ts, 0)
	}
	return player
}
