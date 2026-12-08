package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRunGeneratesAndChecksCustomization(t *testing.T) {
	dir := t.TempDir()
	overlay, out := filepath.Join(dir, "overlay.yaml"), filepath.Join(dir, "customization.yaml")
	if err := os.WriteFile(overlay, []byte("layers: [{id: project}]\nsurfaces: [{id: workflows}]\n"), 0o600); err != nil {
		t.Fatalf("write overlay: %v", err)
	}
	if err := run([]string{"--overlay", overlay, "--out", out}); err != nil {
		t.Fatalf("generate: %v", err)
	}
	if err := run([]string{"--overlay", overlay, "--out", out, "--check"}); err != nil {
		t.Fatalf("check fresh output: %v", err)
	}
	if err := os.WriteFile(out, []byte("stale"), 0o600); err != nil {
		t.Fatalf("make output stale: %v", err)
	}
	for name, args := range map[string][]string{
		"stale output":    {"--overlay", overlay, "--out", out, "--check"},
		"missing paths":   nil,
		"unknown flag":    {"--unknown"},
		"missing overlay": {"--overlay", filepath.Join(dir, "absent.yaml"), "--out", out},
	} {
		if err := run(args); err == nil {
			t.Errorf("%s: run succeeded", name)
		}
	}
}
