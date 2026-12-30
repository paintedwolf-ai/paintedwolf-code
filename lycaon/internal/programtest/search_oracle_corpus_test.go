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

func TestCompatibilityInventoriesFrozenAndComplete(t *testing.T) {
	fzfInv, err := LoadFzfInventory()
	testutil.FailErr(t, "load fzf inventory", err)
	if fzfInv.UpstreamVersion != "v0.73.1" || fzfInv.UpstreamCommit != "ce4bef75954bebd87e0886435bcf8c6904328ab0" {
		t.Fatalf("unexpected fzf pin: %s %s", fzfInv.UpstreamVersion, fzfInv.UpstreamCommit)
	}
	if len(fzfInv.Flags) != pinnedFzfFlagCount {
		t.Fatalf("expected %d fzf flags, got %d", pinnedFzfFlagCount, len(fzfInv.Flags))
	}
	if len(fzfInv.Actions) != pinnedFzfActionCount {
		t.Fatalf("expected %d fzf actions, got %d", pinnedFzfActionCount, len(fzfInv.Actions))
	}
	actionSpellings := 0
	for _, a := range fzfInv.Actions {
		actionSpellings += len(a.Spellings)
	}
	if actionSpellings != pinnedFzfActionSpellingCount {
		t.Fatalf("expected %d fzf action spellings, got %d", pinnedFzfActionSpellingCount, actionSpellings)
	}
	if got := FzfInventoryGrammarSHA256(fzfInv); got != pinnedFzfInventoryGrammarSHA256 {
		t.Fatalf("fzf inventory grammar digest mismatch: got %s, want %s", got, pinnedFzfInventoryGrammarSHA256)
	}
	for _, f := range fzfInv.Flags {
		if f.Canonical == "" || f.ArgKind == "" || f.Owner == "" || len(f.Modes) == 0 || f.UpstreamRef == "" || f.ComparisonID == "" {
			t.Fatalf("incomplete fzf inventory row: %+v", f)
		}
	}
	for _, p := range fzfInv.HostPolicyDifferences {
		if p.ExistingRule == "" || p.Trigger == "" || p.AllowedFixture == "" || p.DeniedFixture == "" {
			t.Fatalf("incomplete fzf host-policy difference: %+v", p)
		}
	}

	rtInv, err := LoadReadtagsInventory()
	testutil.FailErr(t, "load readtags inventory", err)
	if rtInv.UpstreamVersion != "v6.2.0" || rtInv.UpstreamCommit != "74ff528625fa9d2240e685a3b6e6eaf63c1f8430" {
		t.Fatalf("unexpected readtags pin: %s %s", rtInv.UpstreamVersion, rtInv.UpstreamCommit)
	}
	if len(rtInv.Options) != pinnedReadtagsOptionCount {
		t.Fatalf("expected %d readtags options, got %d", pinnedReadtagsOptionCount, len(rtInv.Options))
	}
	wantDSLCounts := map[string]int{
		"filter":    pinnedReadtagsFilterDSLCount,
		"sorter":    pinnedReadtagsSorterDSLCount,
		"formatter": pinnedReadtagsFormatterDSLCount,
	}
	for kind, wantCount := range wantDSLCounts {
		if len(rtInv.DSLTerms[kind]) != wantCount {
			t.Fatalf("expected %d readtags %s DSL terms, got %d", wantCount, kind, len(rtInv.DSLTerms[kind]))
		}
	}
	if got := ReadtagsInventoryGrammarSHA256(rtInv); got != pinnedReadtagsInventoryGrammarSHA256 {
		t.Fatalf("readtags inventory grammar digest mismatch: got %s, want %s", got, pinnedReadtagsInventoryGrammarSHA256)
	}

	oracles, err := LoadUpstreamOracles()
	testutil.FailErr(t, "load upstream oracles", err)
	if len(oracles.Oracles) < 20 {
		t.Fatalf("expected pinned upstream oracle cases, got %d", len(oracles.Oracles))
	}
	matrix, err := LoadAcceptanceMatrix()
	testutil.FailErr(t, "load acceptance matrix", err)
	testutil.FailErr(t, "validate inventory-to-fixture coverage", ValidateInventoryCoverage(fzfInv, rtInv, oracles, matrix))

	// Negative control 1: dropping a referenced fixture MUST fail validation.
	dropped := oracles
	dropped.Oracles = append([]UpstreamOracleCase(nil), oracles.Oracles[1:]...)
	if err := ValidateInventoryCoverage(fzfInv, rtInv, dropped, matrix); err == nil {
		t.Fatal("expected ValidateInventoryCoverage to fail when a referenced oracle fixture is dropped")
	}

	// Negative control 2: corrupting an oracle stdout_sha256 digest MUST fail validation.
	corrupted := oracles
	corrupted.Oracles = append([]UpstreamOracleCase(nil), oracles.Oracles...)
	corrupted.Oracles[0].StdoutSHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
	if err := ValidateInventoryCoverage(fzfInv, rtInv, corrupted, matrix); err == nil {
		t.Fatal("expected ValidateInventoryCoverage to fail when an oracle stdout_sha256 is corrupted")
	}

	// Negative control 3: substituting an unrelated oracle (whose argv lacks the flag) MUST fail.
	substituted := fzfInv
	substituted.Flags = append([]CompatibilityFlagEntry(nil), fzfInv.Flags...)
	substituted.Flags[0].FixtureID = "fzf-basic-filter"
	if err := ValidateInventoryCoverage(substituted, rtInv, oracles, matrix); err == nil {
		t.Fatal("expected ValidateInventoryCoverage to reject an unrelated fixture substitution")
	}
}
