package core

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPlayerRecordCarriesQueueBlobAndTeamLabel verifies the queue record's
// shape: a player record carries its queue id, the opaque external-data blob,
// and its seated team label, and all three survive the bus's JSON wire
// serialization — the record is what the queue streams carry, so it must ride
// them intact (design D7/D8/D9).
func TestPlayerRecordCarriesQueueBlobAndTeamLabel(t *testing.T) {
	createdAt := time.Now().Truncate(time.Millisecond) // wire-stable timestamps
	blob := []byte(`{"tier":"gold","client":"client-a"}`)
	original := Player{
		ID:           "player-1",
		Address:      "10.0.0.1:7777",
		Latency:      42,
		Region:       "eu",
		State:        PlayerWaiting,
		CreatedAt:    createdAt,
		QueueID:      "ranked",
		ExternalData: blob,
		TeamLabel:    "red",
	}

	data, err := json.Marshal(original)
	require.NoError(t, err)

	var got Player
	require.NoError(t, json.Unmarshal(data, &got))
	assert.Equal(t, original.ID, got.ID)
	assert.Equal(t, original.QueueID, got.QueueID)
	assert.Equal(t, original.ExternalData, got.ExternalData)
	assert.Equal(t, original.TeamLabel, got.TeamLabel)
	assert.Equal(t, original.CreatedAt.UnixMilli(), got.CreatedAt.UnixMilli())

	// The wire shape pins the field names: queue_id, external_data, and
	// team_label are the record's keys on the queue streams.
	var shape map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &shape))
	assert.Contains(t, shape, "queue_id")
	assert.Contains(t, shape, "external_data")
	assert.Contains(t, shape, "team_label")
}
