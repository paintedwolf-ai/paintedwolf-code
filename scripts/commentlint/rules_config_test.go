package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSuppressedRequiresExactRuleName(t *testing.T) {
	if suppressed("// commentlint:allow work-marker-extra", "work-marker") {
		t.Fatal("allow work-marker-extra must not suppress work-marker")
	}
	if suppressed("// commentlint:allow forbid:foo-bar", "forbid:foo") {
		t.Fatal("allow forbid:foo-bar must not suppress forbid:foo")
	}
	if !suppressed("// commentlint:allow work-marker", "work-marker") {
		t.Fatal("exact allow work-marker must suppress work-marker")
	}
	if !suppressed("// commentlint:allow work-marker (tracked externally)", "work-marker") {
		t.Fatal("allow work-marker followed by explanation must suppress work-marker")
	}
}

func TestLoadConfigRefusesTrailingSecondJSONObject(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "commentlint.json")
	if err := os.WriteFile(cfgPath, []byte(`{"max_line_length": 120}{"local_home_paths": false}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if _, err := loadConfig(dir, cfgPath); err == nil {
		t.Fatal("loadConfig accepted trailing second JSON object; want error")
	}
}
