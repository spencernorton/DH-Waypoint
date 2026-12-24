package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestScrubBlockedQueuePayload(t *testing.T) {
	mgr := csamblocklist.New(csamblocklist.NewDefaultConfig(), nil, csamblocklist.NewMetrics(), nil, nil)
	blocked := protocol.InfoHashV1(protocol.ID{0xba, 0xd0, 0x01})
	clean := protocol.InfoHashV1(protocol.ID{0x11, 0x22, 0x33})
	mgr.Observe(context.Background(), "crawler", blocked)

	// Batch with both blocked and clean hashes scrubs ONLY the blocked hash.
	mixedPayload, err := json.Marshal(map[string]any{
		"InfoHashes": []protocol.InfoHash{blocked, clean},
	})
	require.NoError(t, err)
	scrubbed, deleteRow, changed := scrubBlockedQueuePayload(string(mixedPayload), mgr)
	require.True(t, changed)
	require.False(t, deleteRow)
	require.NotContains(t, scrubbed, blocked.String())
	require.Contains(t, scrubbed, clean.String())

	// Batch containing ONLY blocked hashes signals full row deletion.
	onlyBlocked, err := json.Marshal(map[string]any{
		"InfoHashes": []protocol.InfoHash{blocked},
	})
	require.NoError(t, err)
	_, deleteRow, changed = scrubBlockedQueuePayload(string(onlyBlocked), mgr)
	require.True(t, changed)
	require.True(t, deleteRow)

	// Clean batch is untouched.
	onlyClean, err := json.Marshal(map[string]any{
		"InfoHashes": []protocol.InfoHash{clean},
	})
	require.NoError(t, err)
	_, deleteRow, changed = scrubBlockedQueuePayload(string(onlyClean), mgr)
	require.False(t, changed)
	require.False(t, deleteRow)
}
