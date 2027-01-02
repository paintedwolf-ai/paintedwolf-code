package fileoutline

import (
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

var generatedParserVersionRe = regexp.MustCompile(`const generatedParserVersion = "([0-9a-f]{64})"`)

func TestGeneratedParserVersionMatchesTree(t *testing.T) {
	if len(generatedParserVersion) != 64 {
		t.Fatalf("generatedParserVersion len = %d, want 64 hex chars", len(generatedParserVersion))
	}
	if _, err := hex.DecodeString(generatedParserVersion); err != nil {
		t.Fatalf("generatedParserVersion is not valid hex: %v", err)
	}
	script := filepath.Join("..", "..", "..", "scripts", "codegen-parser-version.py")
	cmd := exec.CommandContext(t.Context(), "python3", script, "--check")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("codegen-parser-version.py --check failed: %v\n%s", err, out)
	}
}

func TestParserSourceChangeInvalidatesAnalysisVersionAndCache(t *testing.T) {
	script := filepath.Join("..", "..", "..", "scripts", "codegen-parser-version.py")
	parserDir := t.TempDir()
	srcPath := filepath.Join(parserDir, "parser.go")
	outPath := filepath.Join(t.TempDir(), "parser_version.generated.go")

	testutil.FailErr(t, "write initial parser source", os.WriteFile(srcPath, []byte("package gotreesitter\nfunc Parse() int { return 1 }\n"), 0o644))
	if out, err := exec.CommandContext(t.Context(), "python3", script, "--parser-dir", parserDir, "--out", outPath).CombinedOutput(); err != nil {
		t.Fatalf("generate v1 failed: %v\n%s", err, out)
	}
	if out, err := exec.CommandContext(t.Context(), "python3", script, "--parser-dir", parserDir, "--out", outPath, "--check").CombinedOutput(); err != nil {
		t.Fatalf("check v1 failed: %v\n%s", err, out)
	}
	v1 := readGeneratedParserVersion(t, outPath)

	// Mutate the parser source and verify --check rejects the stale generated file.
	testutil.FailErr(t, "update parser source", os.WriteFile(srcPath, []byte("package gotreesitter\nfunc Parse() int { return 2 }\n"), 0o644))
	if err := exec.CommandContext(t.Context(), "python3", script, "--parser-dir", parserDir, "--out", outPath, "--check").Run(); err == nil {
		t.Fatal("codegen-parser-version.py --check succeeded after parser source changed")
	}
	if out, err := exec.CommandContext(t.Context(), "python3", script, "--parser-dir", parserDir, "--out", outPath).CombinedOutput(); err != nil {
		t.Fatalf("generate v2 failed: %v\n%s", err, out)
	}
	v2 := readGeneratedParserVersion(t, outPath)
	if v1 == v2 {
		t.Fatalf("parser digest did not change after source edit: %s", v1)
	}

	av1 := analysisVersionForParser(v1)
	av2 := analysisVersionForParser(v2)
	if av1 == av2 {
		t.Fatalf("AnalysisVersion did not change when parser digest changed: %s", av1)
	}

	// Verify the analysis cache re-reads and re-analyzes the same file under the new version.
	origVersion := processAnalysisVersion
	t.Cleanup(func() { processAnalysisVersion = origVersion })

	cache := newAnalysisCache(8, 1<<20)
	var builds int
	build := func() Result {
		builds++
		return Result{Language: "go", Symbols: []Symbol{{Kind: "function", Name: "Run", Line: 1}}}
	}
	src := []byte("package p\nfunc Run() {}\n")

	processAnalysisVersion = func() string { return av1 }
	cache.analyze(t.Context(), "main.go", src, build)
	cache.analyze(t.Context(), "main.go", src, build)
	if builds != 1 {
		t.Fatalf("builds under v1 = %d, want 1", builds)
	}

	processAnalysisVersion = func() string { return av2 }
	cache.analyze(t.Context(), "main.go", src, build)
	if builds != 2 {
		t.Fatalf("builds after parser version change = %d, want 2 (cache must re-analyze)", builds)
	}
}

func readGeneratedParserVersion(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	testutil.FailErr(t, "read generated parser version", err)
	m := generatedParserVersionRe.FindSubmatch(data)
	if len(m) != 2 {
		t.Fatalf("generated file missing generatedParserVersion const:\n%s", data)
	}
	return string(m[1])
}
