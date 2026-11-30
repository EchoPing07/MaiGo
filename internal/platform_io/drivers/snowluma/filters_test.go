package snowluma

import "testing"

func TestMessageFiltersPythonRegexSyntax(t *testing.T) {
	settings := DefaultSettings()
	settings.Filters.RegexFilterEnabled = true
	settings.Filters.RegexFilterMode = "blacklist"
	settings.Filters.RegexFilterPatterns = []string{
		`(?P<word>\b\w+)\s+(?P=word)`,
		`(?<=@)\w+`,
		`\A广告\d+\Z`,
	}
	filters := NewMessageFilters(settings)
	for _, text := range []string{"重复 重复", "联系 @alice", "广告123"} {
		if drop, _ := filters.dropText(text); !drop {
			t.Fatalf("pattern set did not match %q", text)
		}
	}
	for _, text := range []string{"广告123\n", "普通消息"} {
		if drop, _ := filters.dropText(text); drop {
			t.Fatalf("unexpected drop for %q", text)
		}
	}
}

func TestMessageFiltersWhitelistWithoutPatternsDropsAll(t *testing.T) {
	settings := DefaultSettings()
	settings.Filters.RegexFilterEnabled = true
	settings.Filters.RegexFilterMode = "whitelist"
	filters := NewMessageFilters(settings)
	drop, reason := filters.dropText("任意消息")
	if !drop || reason != "regex_whitelist" {
		t.Fatalf("drop = %v, reason = %q", drop, reason)
	}
}

func TestMessageFiltersDisabledRegexAllowsAll(t *testing.T) {
	settings := DefaultSettings()
	settings.Filters.RegexFilterEnabled = false
	settings.Filters.RegexFilterMode = "whitelist"
	if drop, _ := NewMessageFilters(settings).dropText("任意消息"); drop {
		t.Fatal("disabled regex filter dropped a message")
	}
}
