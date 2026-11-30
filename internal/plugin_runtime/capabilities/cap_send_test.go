package capabilities

import "testing"

func TestBuildSendRequestKeepsForwardStorageFlags(t *testing.T) {
	req := buildSendRequest("forward", "maibot-team.snowluma-adapter", map[string]any{
		"stream_id":               "stream",
		"storage_message":         true,
		"sync_to_maisaka_history": true,
		"messages":                []any{},
	})
	if req.StorageMessage == nil || !*req.StorageMessage {
		t.Fatalf("storage_message = %#v", req.StorageMessage)
	}
	if req.SyncToMaisakaHistory == nil || !*req.SyncToMaisakaHistory {
		t.Fatalf("sync_to_maisaka_history = %#v", req.SyncToMaisakaHistory)
	}

	absent := buildSendRequest("text", "plugin", map[string]any{"stream_id": "stream"})
	if absent.StorageMessage != nil || absent.SyncToMaisakaHistory != nil {
		t.Fatalf("absent flags must stay nil: %#v %#v", absent.StorageMessage, absent.SyncToMaisakaHistory)
	}
}
