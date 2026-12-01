package snowluma

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBanTrackerLoadDefaultsMissingLiftTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ban_state.json")
	content := `[{"group_id":"1","user_id":"2"},{"group_id":3,"user_id":4,"lift_time":"nope"},{"group_id":"","user_id":"5"}]`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	tracker := banTracker{path: path, records: map[string]banRecord{}}
	tracker.load()
	if len(tracker.records) != 2 {
		t.Fatalf("records = %#v", tracker.records)
	}
	for _, record := range tracker.records {
		if record.LiftTime != -1 {
			t.Fatalf("missing or invalid lift_time must default to -1: %#v", record)
		}
	}
	if _, ok := tracker.records["3:4"]; !ok {
		t.Fatalf("numeric IDs were not normalized: %#v", tracker.records)
	}
}

func TestBanTrackerRecordsAndClearsNotices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ban_state.json")
	tracker := banTracker{path: path, records: map[string]banRecord{}}
	before := time.Now().Unix()
	tracker.record(map[string]any{
		"notice_type": "group_ban", "sub_type": "ban", "group_id": "10", "user_id": "20", "duration": 60,
	})
	record, ok := tracker.records["10:20"]
	if !ok || record.LiftTime < before+59 || record.LiftTime > before+61 {
		t.Fatalf("ban record = %#v", record)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("ban state was not persisted: %v", err)
	}

	tracker.record(map[string]any{
		"notice_type": "group_ban", "sub_type": "lift_ban", "group_id": "10", "user_id": "20",
	})
	if _, ok := tracker.records["10:20"]; ok {
		t.Fatal("lift_ban did not remove the record")
	}

	tracker.record(map[string]any{
		"notice_type": "group_ban", "sub_type": "whole_lift_ban", "group_id": "10", "user_id": "0",
		"is_natural_lift": true,
	})
	if len(tracker.records) != 0 {
		t.Fatalf("synthesized natural lift was recorded again: %#v", tracker.records)
	}
}

func TestBanTrackerRefreshLiftsExpiredMember(t *testing.T) {
	tracker := banTracker{records: map[string]banRecord{
		"10:20": {GroupID: "10", UserID: "20", LiftTime: time.Now().Add(-time.Second).Unix()},
	}}
	record := tracker.records["10:20"]
	if !tracker.refresh(record, record.LiftTime, true) {
		t.Fatal("expired record was not lifted")
	}
	if len(tracker.records) != 0 {
		t.Fatalf("record still present: %#v", tracker.records)
	}
	if tracker.refresh(record, record.LiftTime, true) {
		t.Fatal("already removed record must not emit twice")
	}
}

func TestBanTrackerRefreshUpdatesRemoteLiftTime(t *testing.T) {
	tracker := banTracker{records: map[string]banRecord{
		"10:20": {GroupID: "10", UserID: "20", LiftTime: -1},
	}}
	record := tracker.records["10:20"]
	next := time.Now().Add(time.Hour).Unix()
	if !tracker.refresh(record, next, false) {
		t.Fatal("remote lift time change was ignored")
	}
	if got := tracker.records["10:20"].LiftTime; got != next {
		t.Fatalf("lift_time = %d, want %d", got, next)
	}
	if tracker.refresh(tracker.records["10:20"], next, false) {
		t.Fatal("unchanged record must not rewrite state")
	}
}
