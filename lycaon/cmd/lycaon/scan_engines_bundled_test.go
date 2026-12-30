package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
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
	if err := runScanEnginesList(moduleRoot, projectDir); err != nil {
		t.Fatalf("runScanEnginesList failed: %v", err)
	}
	if err := runScanEnginesValidate(moduleRoot, projectDir, nil); err != nil {
		t.Fatalf("runScanEnginesValidate failed: %v", err)
	}

	presentBin := filepath.Join(t.TempDir(), "custom-scanner")
	testutil.FailErr(t, "write scanner stub", os.WriteFile(presentBin, []byte("#!/bin/sh\n"), 0o755))
	missingBin := filepath.Join(t.TempDir(), "missing-scanner")

	enabled := true
	required := false
	optional := true
	cases := []struct {
		name         string
		binary       string
		skipMissing  *bool
		wantErr      bool
		wantStatus   string
		wantIssueSub string
	}{
		{
			name:       "found",
			binary:     presentBin,
			wantErr:    false,
			wantStatus: "custom-ext: ok\n",
		},
		{
			name:         "missing required",
			binary:       missingBin,
			skipMissing:  &required,
			wantErr:      true,
			wantStatus:   "custom-ext: fail\n",
			wantIssueSub: scancatalog.RejectBinaryMissing,
		},
		{
			name:         "missing optional",
			binary:       missingBin,
			skipMissing:  &optional,
			wantErr:      false,
			wantStatus:   "custom-ext: ok\n",
			wantIssueSub: scancatalog.RejectBinaryMissing,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &scancatalog.ScannerConfig{
				Scanners: []scancatalog.ScannerEntry{{
					ID:                  "custom-ext",
					Driver:              scancatalog.DriverExternal,
					Categories:          []string{"sast"},
					Enabled:             &enabled,
					SkipIfBinaryMissing: tc.skipMissing,
					Command:             []string{tc.binary, "--project", scancatalog.ArgTokenProjectDir},
					OutputParser:        scanoutput.OutputParserSARIF,
				}},
			}
			var out bytes.Buffer
			err := writeScanEnginesCheck(&out, cfg, projectDir, true)
			if tc.wantErr && err == nil {
				t.Fatalf("expected install check error, got nil; output:\n%s", out.String())
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected install check error: %v; output:\n%s", err, out.String())
			}
			got := out.String()
			if !strings.Contains(got, tc.wantStatus) {
				t.Fatalf("output missing %q:\n%s", tc.wantStatus, got)
			}
			if tc.wantIssueSub != "" && !strings.Contains(got, tc.wantIssueSub) {
				t.Fatalf("output missing issue %q:\n%s", tc.wantIssueSub, got)
			}
			wantArgv := fmt.Sprintf("  argv: %q\n", []string{tc.binary, "--project", projectDir})
			if !strings.Contains(got, wantArgv) {
				t.Fatalf("output missing expanded argv %q:\n%s", wantArgv, got)
			}
		})
	}
}
