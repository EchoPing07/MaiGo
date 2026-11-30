package snowluma

import (
	"testing"

	"github.com/dlclark/regexp2"
)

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

func TestMessageFiltersPossessiveQuantifiers(t *testing.T) {
	settings := DefaultSettings()
	settings.Filters.RegexFilterEnabled = true
	settings.Filters.RegexFilterMode = "blacklist"
	settings.Filters.RegexFilterPatterns = []string{
		`^a++$`,
		`^b*+c$`,
		`^d?+e$`,
		`^[0-9]{2,3}+$`,
		`^x{,2}+$`,
		`^(ab|cd)++$`,
		`^(?:好)++$`,
		`^好++$`,
		`^(a++b)++$`,
	}
	filters := NewMessageFilters(settings)
	if len(filters.regexPatterns) != len(settings.Filters.RegexFilterPatterns) {
		t.Fatalf("compiled %d/%d patterns", len(filters.regexPatterns), len(settings.Filters.RegexFilterPatterns))
	}
	for _, text := range []string{"aaa", "c", "bbbc", "e", "de", "12", "123", "", "xx", "abcdab", "好好", "aabaaab"} {
		if drop, _ := filters.dropText(text); !drop {
			t.Fatalf("possessive pattern set did not match %q", text)
		}
	}
	for _, text := range []string{"1234", "xxx"} {
		if drop, _ := filters.dropText(text); drop {
			t.Fatalf("unexpected drop for %q", text)
		}
	}

	// 验证占有量词真正禁止回溯，而不是退化为普通贪婪量词
	for _, tc := range []struct {
		pattern string
		input   string
		want    bool
	}{
		{`^a++a$`, "aaa", false},
		{`^\d++\d$`, "123", false},
		{`^.*+x$`, "abx", false},
		{`^(a)++a$`, "aaa", false},
		{`^a?+a$`, "a", false},
	} {
		re, err := regexp2.Compile(pythonPattern(tc.pattern), regexp2.None)
		if err != nil {
			t.Fatalf("compile %q: %v", tc.pattern, err)
		}
		got, err := re.MatchString(tc.input)
		if err != nil {
			t.Fatalf("match %q on %q: %v", tc.pattern, tc.input, err)
		}
		if got != tc.want {
			t.Fatalf("pattern %q on %q = %v, want %v (converted=%q)", tc.pattern, tc.input, got, tc.want, pythonPattern(tc.pattern))
		}
	}
}

func TestMessageFiltersPossessiveBoundariesAndCharClasses(t *testing.T) {
	cases := []struct {
		pattern string
		match   []string
		noMatch []string
	}{
		{`^[a++]+$`, []string{"a+", "++"}, []string{"b"}},
		{`^[]a]+$`, []string{"]a]"}, []string{"b"}},
		{`^a\++$`, []string{"a+", "a+++"}, []string{"a"}},
		{`^a\+++$`, []string{"a+", "a++"}, []string{"a"}},
		{`^\\++$`, []string{`\`, `\\`}, []string{"a"}},
		{`^a{foo}+$`, []string{"a{foo}", "a{foo}}"}, []string{"a{foo}" + "a"}},
	}
	for _, tc := range cases {
		re, err := regexp2.Compile(pythonPattern(tc.pattern), regexp2.None)
		if err != nil {
			t.Fatalf("compile %q (%q): %v", tc.pattern, pythonPattern(tc.pattern), err)
		}
		for _, s := range tc.match {
			if ok, err := re.MatchString(s); err != nil || !ok {
				t.Fatalf("pattern %q should match %q (converted=%q, err=%v)", tc.pattern, s, pythonPattern(tc.pattern), err)
			}
		}
		for _, s := range tc.noMatch {
			if ok, err := re.MatchString(s); err != nil || ok {
				t.Fatalf("pattern %q should not match %q (converted=%q, err=%v)", tc.pattern, s, pythonPattern(tc.pattern), err)
			}
		}
	}
}

func TestMessageFiltersInlineFlags(t *testing.T) {
	settings := DefaultSettings()
	settings.Filters.RegexFilterEnabled = true
	settings.Filters.RegexFilterMode = "blacklist"
	settings.Filters.RegexFilterPatterns = []string{
		`^(?a)\w++$`,
		`^(?u)中文\w+$`,
		`^(?L)locale_\w+$`,
		`^(?ai)hello_[a-z]+$`,
		`^(?a:\w+)\s+中文$`,
		"^(?x)vx\\ \\w ++ # [ignored bracket\n$",
	}
	filters := NewMessageFilters(settings)
	if len(filters.regexPatterns) != len(settings.Filters.RegexFilterPatterns) {
		t.Fatalf("compiled %d/%d patterns", len(filters.regexPatterns), len(settings.Filters.RegexFilterPatterns))
	}
	for _, text := range []string{"abc_123", "中文测试", "locale_ok", "HELLO_world", "ascii 中文", "vx word"} {
		if drop, _ := filters.dropText(text); !drop {
			t.Fatalf("inline flag pattern set did not match %q", text)
		}
	}
	for _, text := range []string{"纯中文", "中文 中文"} {
		if drop, _ := filters.dropText(text); drop {
			t.Fatalf("unexpected drop for %q", text)
		}
	}

	// 验证 (?a) 下字符类与边界行为
	for _, tc := range []struct {
		pattern string
		input   string
		want    bool
	}{
		{`^(?a)\w+$`, "中文", false},
		{`^(?a)\d+$`, "٠١٢", false},
		{`^(?a)\s+$`, "\u00a0", false},
		{`^(?a)[\D]+$`, "中文a", true},
		{`^(?a)[\D]+$`, "5", false},
		{`(?a)\bfoo\b`, "中文foo中文", true},
		{`(?au)^\w+$`, "中文", true},
	} {
		re, err := regexp2.Compile(pythonPattern(tc.pattern), regexp2.None)
		if err != nil {
			t.Fatalf("compile %q (%q): %v", tc.pattern, pythonPattern(tc.pattern), err)
		}
		if got, err := re.MatchString(tc.input); err != nil || got != tc.want {
			t.Fatalf("pattern %q on %q = %v (want %v, converted=%q, err=%v)", tc.pattern, tc.input, got, tc.want, pythonPattern(tc.pattern), err)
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
