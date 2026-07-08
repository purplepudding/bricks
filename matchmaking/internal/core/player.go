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

// Player represents a player waiting to be matched
type Player struct {
	ID        string      `json:"id"`
	Address   string      `json:"address"`
	Latency   int         `json:"latency"` // in milliseconds
	Region    string      `json:"region"`
	State     PlayerState `json:"state"`
	CreatedAt time.Time   `json:"created_at"`
}
