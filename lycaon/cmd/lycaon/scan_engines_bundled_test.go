package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestVerifyBundledRejectsInvalidArguments(t *testing.T) {
	for _, args := range [][]string{nil, {"--root"}, {"--root", "/tmp", "extra"}, {"--unknown"}} {
		if err := runVerifyBundledEngine(args); err == nil {
			t.Fatalf("accepted invalid verification arguments: %v", args)
		}
	}
}

func TestRunScanEnginesListCheckAndValidate(t *testing.T) {
	moduleRoot := configlayout.FindModuleRoot()
	projectDir := t.TempDir()
	configRoot := t.TempDir()
	binDir := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, configRoot)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", binDir)

	if err := runScanEnginesList(moduleRoot, projectDir); err != nil {
		t.Fatalf("runScanEnginesList failed: %v", err)
	}
	if err := runScanEnginesValidate(moduleRoot, projectDir, nil); err != nil {
		t.Fatalf("runScanEnginesValidate failed: %v", err)
	}

	// Deterministic valid catalog: isolated PATH with a real executable for an external engine.
	validBin := filepath.Join(binDir, "custom-valid-scanner")
	testutil.FailErr(t, "write valid scanner binary", os.WriteFile(validBin, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	validOverlay := `scanners:
  - id: custom-valid-engine
    driver: external
    engine: custom-valid-engine
    scope_kind: source
    enabled: true
    skip_if_binary_missing: false
    command: ["custom-valid-scanner", "{{scan_target}}"]
    output_parser: sarif
    categories: ["sast"]
`
	testutil.FailErr(t, "write valid user scanners overlay", os.WriteFile(scancatalog.UserScannersPath(configRoot), []byte(validOverlay), 0o600))

	var validOut bytes.Buffer
	testutil.FailErr(t, "runScanEnginesCheck valid catalog", runScanEnginesCheckTo(moduleRoot, projectDir, []string{"--dry-run"}, &validOut))
	if !strings.Contains(validOut.String(), "custom-valid-engine: ok\n") {
		t.Fatalf("valid check output missing custom-valid-engine ok: %s", validOut.String())
	}
	if !strings.Contains(validOut.String(), "argv: [\"custom-valid-scanner\"") {
		t.Fatalf("valid dry-run output missing expanded argv: %s", validOut.String())
	}

	// Deterministic broken catalog: required external engine missing from isolated PATH must fail and name the engine.
	brokenOverlay := `scanners:
  - id: custom-broken-engine
    driver: external
    engine: custom-broken-engine
    scope_kind: source
    enabled: true
    skip_if_binary_missing: false
    command: ["missing-custom-scanner", "{{scan_target}}"]
    output_parser: sarif
    categories: ["sast"]
`
	testutil.FailErr(t, "write broken user scanners overlay", os.WriteFile(scancatalog.UserScannersPath(configRoot), []byte(brokenOverlay), 0o600))

	var brokenOut bytes.Buffer
	err := runScanEnginesCheckTo(moduleRoot, projectDir, []string{"--dry-run"}, &brokenOut)
	if err == nil {
		t.Fatalf("broken catalog check succeeded; output:\n%s", brokenOut.String())
	}
	if !strings.Contains(brokenOut.String(), "custom-broken-engine: fail\n") {
		t.Fatalf("broken check output missing affected engine identity: %s", brokenOut.String())
	}
	if !strings.Contains(brokenOut.String(), scancatalog.RejectBinaryMissing) {
		t.Fatalf("broken check output missing binary-missing diagnostic: %s", brokenOut.String())
	}
}
