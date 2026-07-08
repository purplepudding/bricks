package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"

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

// Store implements [core.PlayerStore].
func (v *ValkeyStore) Store(ctx context.Context, player core.Player) error {
	// Set player fields including search tags for FT.SEARCH
	result := v.cli.Do(ctx, v.cli.B().
		Hset().
		Key(fmt.Sprintf("player:%s", player.ID)).
		FieldValue().
		FieldValue("state", string(core.PlayerWaiting)). //TODO use an enum-like for this
		FieldValue("address", player.Address).
		FieldValue("created_at", strconv.FormatInt(player.CreatedAt.Unix(), 10)).
		Build(),
	)
	if result.Error() != nil {
		return fmt.Errorf("failed to store player: %w", result.Error())
	}

	// create FT index if it doesn't already exist
	// TODO does this need to be done on every call or can we set it up as a "migration"?
	indexResult := v.cli.Do(ctx, v.cli.B().
		FtCreate().
		Index("player_index").
		OnHash().
		Prefix(1).Prefix("player:"). // Index hash fields with pattern
		Schema().
		FieldName("state").Text().
		FieldName("region").Text().
		FieldName("created_at").Numeric().
		//TODO add vector fields
		Build(),
	)

	// Index creation might fail if already exists, which is OK
	err := indexResult.Error()
	if err != nil && !strings.Contains(err.Error(), "index already exists") {
		return err
	}
	return nil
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

	pm, err := res.AsStrMap()
	if err != nil {
		return core.Player{}, err
	}

	return PlayerFromMap(pm), nil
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
		players[i] = PlayerFromMap(c.Doc)
	}

	// TODO update players states here (they're now matched, which should also trigger subscriptions to give data back)

	return core.Match{
		Parties: [][]core.Player{players}, //TODO work out how we make multiple "parties" for this.
		Server:  "todo",
	}, nil
}

func PlayerFromMap(m map[string]string) core.Player {
	return core.Player{
		ID: m["id"],
		// State: pm["state"],
	}
}
