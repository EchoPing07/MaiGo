package test

import (
	"os"
	"path/filepath"
	"testing"

	"MaiGo/internal/prompt"
)

func TestClearPromptCacheReloadsCustomPrompts(t *testing.T) {
	root := t.TempDir()
	customRoot := prompt.CustomPromptsRoot(root)
	localeDir := filepath.Join(customRoot, "zh-CN")
	if err := os.MkdirAll(localeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const sample = "hello {name}"
	promptFile := filepath.Join(localeDir, "sample.prompt")
	if err := os.WriteFile(promptFile, []byte(sample), 0o644); err != nil {
		t.Fatal(err)
	}
	manager, err := prompt.NewManager()
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.LoadFromDir(customRoot); err != nil {
		t.Fatal(err)
	}
	got, err := manager.Get("sample")
	if err != nil || got != sample {
		t.Fatalf("before clear: got %q err=%v", got, err)
	}
	prompt.RegisterCacheInvalidator(func() {
		_ = manager.LoadFromDir(customRoot)
	})
	if err := os.WriteFile(promptFile, []byte("updated {name}"), 0o644); err != nil {
		t.Fatal(err)
	}
	prompt.ClearPromptCache()
	got, err = manager.Get("sample")
	if err != nil || got != "updated {name}" {
		t.Fatalf("after clear: got %q err=%v", got, err)
	}
}