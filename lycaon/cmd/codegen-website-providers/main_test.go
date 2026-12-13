package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
)

func TestRunGeneratesAndChecksProviders(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{config.Providers: "providers:\n  - id: p\n    label: P\n    base_url: https://p.example/v1\n    api_key_env: P_KEY\n    models: []\n"})
	dir := t.TempDir()
	overlay, out := filepath.Join(dir, "overlay.yaml"), filepath.Join(dir, "providers.yaml")
	if err := os.WriteFile(overlay, []byte("groups:\n  - id: cloud\n    label: Cloud\nproviders:\n  p: {}\n"), 0o600); err != nil {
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
