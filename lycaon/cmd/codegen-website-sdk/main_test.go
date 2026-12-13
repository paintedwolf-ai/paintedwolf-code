package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
)

// A complete overlay is exercised in internal/website; here the command must
// refuse what the projection refuses.
func TestRunRefusesIncompleteInput(t *testing.T) {
	dir := t.TempDir()
	overlay, out := filepath.Join(dir, "overlay.yaml"), filepath.Join(dir, "sdk.yaml")
	if err := os.WriteFile(overlay, []byte("gates: {}\n"), 0o600); err != nil {
		t.Fatalf("write overlay: %v", err)
	}
	root := configlayout.FindModuleRoot()
	for name, args := range map[string][]string{
		"overlay without prose": {"--root", root, "--overlay", overlay, "--out", out},
		"missing paths":         {"--root", root},
		"unknown flag":          {"--unknown"},
		"missing overlay":       {"--root", root, "--overlay", filepath.Join(dir, "absent.yaml"), "--out", out},
	} {
		if err := run(args); err == nil {
			t.Errorf("%s: run succeeded", name)
		}
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("refused run wrote output: %v", err)
	}
}
