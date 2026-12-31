package core

import "time"

// PlayerState represents a player's current state in the matchmaking process
type PlayerState string

// PlayerState constants define the lifecycle of a player
const (
	PlayerWaiting  PlayerState = "waiting" // Player is waiting to be matched
	PlayerMatched  PlayerState = "matched" // Player has been matched with others
	PlayerInGame   PlayerState = "in_game" // Player is actively playing
	PlayerTimedOut PlayerState = "timeout" // Player's match attempt timed out
)

// Player represents a player waiting to be matched. The record is the queue's
// persisted state (players are not stored separately on enrollment), so it
// carries everything the queue-scoped flow needs (design D7/D8/D9):
type Player struct {
	ID        string      `json:"id"`
	Address   string      `json:"address"`
	Latency   int         `json:"latency"` // in milliseconds
	Region    string      `json:"region"`
	State     PlayerState `json:"state"`
	CreatedAt time.Time   `json:"created_at"`
	// QueueID is the matchmaking queue the player enrolled on. The record
	// is self-describing so dissolution and rejection re-enqueues return
	// the player to its own queue without the worker having to remember it.
	QueueID string `json:"queue_id"`
	// ExternalData is the opaque enrollment blob: read-only passthrough to
	// the external matchmaking and allocation services, never interpreted
	// by Bricks (design D9). It rides every re-enqueue untouched.
	ExternalData []byte `json:"external_data"`
	// TeamLabel is the team the player is seated in, set at seating (design
	// D8); it is empty while the player waits. It feeds the guardrail and
	// the MatchFound construction.
	TeamLabel string `json:"team_label"`
}
