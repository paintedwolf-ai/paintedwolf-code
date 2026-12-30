package search

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWarm100kBaselineVsIndexed(t *testing.T) {
	root := t.TempDir()
	resolved, err := filepath.EvalSymlinks(root)
	testutil.FailErr(t, "resolve temp root", err)

	// Build 200 dirs x 500 files (100,000 files) in full mode, or 20 dirs x
	// 50 files (1,000 files) under -short, plus 10 scattered targets.
	dirs, filesPerDir, targetStride := 200, 500, 20
	if testing.Short() {
		dirs, filesPerDir, targetStride = 20, 50, 2
	}
	for d := range dirs {
		dirPath := filepath.Join(resolved, fmt.Sprintf("pkg%03d", d))
		testutil.FailErr(t, "mkdir", os.MkdirAll(dirPath, 0o755))
		for f := range filesPerDir {
			p := filepath.Join(dirPath, fmt.Sprintf("file_%04d.txt", f))
			testutil.FailErr(t, "write file", os.WriteFile(p, nil, 0o644))
		}
		if d%targetStride == 0 {
			p := filepath.Join(dirPath, "target_needle.go")
			testutil.FailErr(t, "write target", os.WriteFile(p, []byte("package target\n"), 0o644))
		}
	}

	h := newHarness(t, nil)
	h.root = resolved
	h.tc.Source.Roots[0].Path = resolved

	cat := warmWatchedCatalog(t, h)

	logs := discoveryCapture(t)
	sha := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])
	}

	for _, tc := range []struct {
		name string
		argv []string
	}{
		{name: "100k-rg-files-selective", argv: []string{"rg", "--files", "-g", "*target_needle*"}},
		{name: "100k-find-selective", argv: []string{"find", ".", "-type", "f", "-name", "target_needle.go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.owners.Catalog = cat
			h.owners.PlanMode = PlanModeForceOff
			offRun := h.exec("", tc.argv...)
			if offRun.err != nil || offRun.result.Status != 0 {
				t.Fatalf("baseline failed: err=%v res=%+v", offRun.err, offRun.result)
			}

			h.owners.PlanMode = PlanModeAuto
			onRun := h.exec("", tc.argv...)
			if onRun.err != nil || onRun.result.Status != 0 {
				t.Fatalf("indexed failed: err=%v res=%+v", onRun.err, onRun.result)
			}

			if sha(offRun.stdout) != sha(onRun.stdout) || offRun.result.Status != onRun.result.Status {
				t.Fatalf("100k parity mismatch: off=%q on=%q", offRun.stdout, onRun.stdout)
			}
			offWork := logs.records[offRun.execution]
			onWork := logs.records[onRun.execution]
			if onWork["indexed_plans"] < 1 {
				t.Fatalf("expected indexed_plans >= 1, got %v", onWork)
			}
			if onWork["entries"] > offWork["entries"]/10 {
				t.Fatalf("failed >=90%% reduction: on=%d off=%d", onWork["entries"], offWork["entries"])
			}
			if onWork["directory_live_lists"] != 0 {
				t.Fatalf("expected 0 directory_live_lists, got %d", onWork["directory_live_lists"])
			}
			t.Logf("%s: entries %d -> %d (%.3f%% reduction) | metadata_reads %d -> %d | dir_live_lists %d -> %d | dir_reuses %d -> %d | rows_examined=%d candidates=%d",
				tc.name,
				offWork["entries"], onWork["entries"],
				100.0*(1.0-float64(onWork["entries"])/float64(offWork["entries"])),
				offWork["entry_metadata_reads"], onWork["entry_metadata_reads"],
				offWork["directory_live_lists"], onWork["directory_live_lists"],
				offWork["directory_reuses"], onWork["directory_reuses"],
				onWork["indexed_rows_examined"], onWork["indexed_candidates"])
		})
	}
}
