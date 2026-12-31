package registry

import (
	"google.golang.org/protobuf/types/known/structpb"
)

// defaultQueueTeamLabel is the seeded default queue's single team: every
// match on the default queue is formed on this one team, mirroring the
// pre-change teamless match shape. The label is arbitrary — labels are the
// teams' external identity (design D8) — and "all" reads naturally on the
// player-facing MatchFound entries.
const defaultQueueTeamLabel = "all"

// defaultQueueTeamSize mirrors the removed `match_size` static config (2):
// the seeded default queue completes matches at today's size (design D10).
const defaultQueueTeamSize = 2

// SeedSnapshot builds the settings snapshot a deployment seeds into the
// `queues` key: the `default` queue configured to mirror the pre-change
// static behavior (design D10) — a single two-seat team, so matches complete
// at the same size as the old `match_size` config. Every other knob is left
// to the registry's defaults, which mirror today's code constants (design
// D11): player and allocation retry caps 3/3, leaver timeout 30s with 5s
// patchiness, worker and allocator concurrency 1, and no external endpoints —
// the matchmaking and allocation seams off, exactly as today's empty
// `external_addr`/`allocator_addr` config.
//
// Seeding is a deployment prerequisite: the registry never synthesizes a
// queue, and an unseeded settings service leaves the supervisor running zero
// queues (design D5). The write is idempotent — the settings store is
// merge-only and the snapshot carries a single key — so re-seeding replaces
// the same value and preserves every other setting.
func SeedSnapshot() map[string]*structpb.Value {
	// structpb converts the nested maps and lists into their struct and
	// list counterparts. The inputs are static and valid, so the builder's
	// error branch is unreachable — the package's precedent for unreachable
	// errors is a panic (NewLive).
	return map[string]*structpb.Value{
		SettingsKey: {
			Kind: &structpb.Value_ListValue{ListValue: seedList([]any{
				map[string]any{
					FieldQueueID: DefaultQueueID,
					FieldTeams: []any{
						map[string]any{
							FieldTeamLabel: defaultQueueTeamLabel,
							FieldTeamSize:  float64(defaultQueueTeamSize),
						},
					},
				},
			})},
		},
	}
}

// seedList builds a settings list value, panicking on the unreachable
// structpb error branch.
func seedList(items []any) *structpb.ListValue {
	value, err := structpb.NewList(items)
	if err != nil {
		panic("registry: seed snapshot: list construction failed: " + err.Error())
	}
	return value
}
