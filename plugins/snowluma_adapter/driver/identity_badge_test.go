package snowluma

import (
	"testing"
	"time"
)

func TestIdentityOnlyBadgeLifecycle(t *testing.T) {
	settings := DefaultSettings()
	settings.Client.ClientType = "onebot_v11"
	var reports [][]any
	adapter := NewAdapter(settings, &HostHooks{
		ReportStatusBadges: func(badges []any) error {
			reports = append(reports, badges)
			return nil
		},
	})
	adapter.runtime.MarkConnected("123456", "", "onebot_v11")

	lease := adapter.router.IdentityOnlyLease()
	if _, err := lease.Update("123456", "owner", true); err != nil {
		t.Fatal(err)
	}
	adapter.reportIdentityBadge("123456")
	if len(reports) != 1 || len(reports[0]) != 1 {
		t.Fatalf("reports = %#v", reports)
	}
	badge := asMap(reports[0][0])
	if badge["id"] != "identity_only" || badge["label"] != "仅身份查询" {
		t.Fatalf("badge = %#v", badge)
	}
	expiry, ok := badge["expires_at"].(float64)
	if !ok || expiry <= float64(time.Now().Unix()) || expiry > float64(time.Now().Add(20*time.Second).Unix()) {
		t.Fatalf("expires_at = %#v", badge["expires_at"])
	}

	adapter.reportIdentityBadge("123456")
	if len(reports) != 1 {
		t.Fatalf("unchanged badge was reported again: %#v", reports)
	}

	lease.Clear()
	adapter.reportIdentityBadge("")
	if len(reports) != 2 || len(reports[1]) != 0 {
		t.Fatalf("badge was not cleared: %#v", reports)
	}
}
