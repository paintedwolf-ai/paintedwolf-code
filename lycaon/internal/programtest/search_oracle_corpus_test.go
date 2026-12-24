package programtest

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGenerateScaleCorpusDeterministic(t *testing.T) {
	m1 := GenerateScaleCorpus(t, t.TempDir(), ScaleCorpusOptions{
		Dirs:             10,
		FilesPerDir:      10,
		TargetCount:      5,
		SharedPrefixDecl: 25,
		IncludeDecoys:    true,
	})
	m2 := GenerateScaleCorpus(t, t.TempDir(), ScaleCorpusOptions{
		Dirs:             10,
		FilesPerDir:      10,
		TargetCount:      5,
		SharedPrefixDecl: 25,
		IncludeDecoys:    true,
	})
	if m1.FixtureSHA256 == "" || m1.FixtureSHA256 != m2.FixtureSHA256 {
		t.Fatalf("scale corpus hash not deterministic: %q vs %q", m1.FixtureSHA256, m2.FixtureSHA256)
	}
	if m1.Files != 100 || len(m1.TargetPaths) != 5 || len(m1.PrefixDeclPaths) != 25 {
		t.Fatalf("unexpected scale corpus counts: files=%d targets=%d prefix=%d", m1.Files, len(m1.TargetPaths), len(m1.PrefixDeclPaths))
	}
	if m1.HalfMatchCount != m1.Files/2 {
		t.Fatalf("expected exact half match count %d, got %d", m1.Files/2, m1.HalfMatchCount)
	}
	if m1.SiblingDir == "" || m1.DeniedDir == "" {
		t.Fatalf("expected sibling and denied decoy dirs to be populated")
	}

	// Verify exact cross-language parity with Python CF06/CF07 generator.
	pyScript := filepath.Join("..", "..", "..", "scripts", "coordinator-benchmark", "catalog_feed_search", "families", "is01_oracle_cases.py")
	if _, err := os.Stat(pyScript); err == nil {
		if py, err := exec.LookPath("python3"); err == nil {
			out, err := exec.Command(py, pyScript, "10", "10", "5", "25").CombinedOutput()
			testutil.FailErr(t, "run python scale generator: "+string(out), err)
			var pySpec struct {
				Files           int      `json:"files"`
				HalfMatchCount  int      `json:"half_match_count"`
				TargetPaths     []string `json:"target_paths"`
				PrefixDeclPaths []string `json:"prefix_decl_paths"`
				FixtureSHA256   string   `json:"fixture_sha256"`
			}
			testutil.FailErr(t, "unmarshal python scale spec", json.Unmarshal(out, &pySpec))
			if pySpec.FixtureSHA256 != m1.FixtureSHA256 {
				t.Fatalf("Go/Python fixture hash mismatch: go=%s py=%s", m1.FixtureSHA256, pySpec.FixtureSHA256)
			}
			if !reflect.DeepEqual(pySpec.TargetPaths, m1.TargetPaths) {
				t.Fatalf("Go/Python target paths mismatch: go=%v py=%v", m1.TargetPaths, pySpec.TargetPaths)
			}
			if pySpec.HalfMatchCount != m1.Files/2 {
				t.Fatalf("Python half_match_count=%d, want %d", pySpec.HalfMatchCount, m1.Files/2)
			}
		}
	}
}

func TestGenerateAdversarialCorpus(t *testing.T) {
	m := GenerateAdversarialCorpus(t, t.TempDir())
	if m.DeterministicHash == "" {
		t.Fatal("expected non-empty deterministic hash")
	}
}
