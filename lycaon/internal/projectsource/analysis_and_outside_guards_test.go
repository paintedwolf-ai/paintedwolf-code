package projectsource

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSourceSymbolsAndDeclarationsReportOverLimitDistinctFromEmpty(t *testing.T) {
	dir := t.TempDir()
	p := fixtureProject(dir)

	// Genuine empty file.
	testutil.FailErr(t, "write empty.go", os.WriteFile(filepath.Join(dir, "empty.go"), nil, 0o600))

	// File exceeding SourceReadMaxBytes.
	oversized := "package big\nfunc Large() {}\n" + strings.Repeat("// pad\n", (SourceReadMaxBytes/7)+64)
	testutil.FailErr(t, "write large.go", os.WriteFile(filepath.Join(dir, "large.go"), []byte(oversized), 0o600))

	// Empty file succeeds with an empty symbol list.
	emptyRes, err := ListProjectSourceSymbols(t.Context(), p, SourceSymbolsRequest{Path: "empty.go"})
	testutil.FailErr(t, "symbols for empty.go", err)
	if len(emptyRes.Symbols) != 0 {
		t.Fatalf("empty.go symbols = %+v, want empty", emptyRes.Symbols)
	}
	emptySyms, _, _, ok := ReadSourceDeclarationsVersioned(t.Context(), p, p.Roots[0].ID, "empty.go")
	if !ok || len(emptySyms) != 0 {
		t.Fatalf("declarations for empty.go = (%v, ok=%v), want ([], ok=true)", emptySyms, ok)
	}

	// Over-limit file must report ErrSourceTextTooLarge and not succeed as empty.
	if res, err := ListProjectSourceSymbols(t.Context(), p, SourceSymbolsRequest{Path: "large.go"}); !errors.Is(err, ErrSourceTextTooLarge) {
		t.Fatalf("symbols for large.go = (%+v, %v), want ErrSourceTextTooLarge", res, err)
	}
	if syms, _, _, ok := ReadSourceDeclarationsVersioned(t.Context(), p, p.Roots[0].ID, "large.go"); ok {
		t.Fatalf("declarations for large.go succeeded with ok=true syms=%v, want ok=false", syms)
	}
}

func TestOutsidePathRespectsFilesystemCaseSensitivity(t *testing.T) {
	base := t.TempDir()
	upperDir := filepath.Join(base, "App")
	lowerDir := filepath.Join(base, "app")
	testutil.FailErr(t, "mkdir App", os.MkdirAll(upperDir, 0o755))
	testutil.FailErr(t, "mkdir app", os.MkdirAll(lowerDir, 0o755))

	upperInfo, err := os.Stat(upperDir)
	testutil.FailErr(t, "stat App", err)
	lowerInfo, err := os.Stat(lowerDir)
	testutil.FailErr(t, "stat app", err)

	otherFile := filepath.Join(lowerDir, "secret.go")
	testutil.FailErr(t, "write secret.go", os.WriteFile(otherFile, []byte("package app\n"), 0o600))

	snap := SourceIndexSnapshot{rootPaths: []string{upperDir}}
	style := HostSourcePathStyle()
	query := ParseSourceQuery(otherFile, style)

	outside, isOutside := snap.OutsidePath(query, style)
	if os.SameFile(upperInfo, lowerInfo) {
		// Case-insensitive filesystem (e.g., default macOS APFS): same folder.
		if isOutside {
			t.Fatalf("same inode on case-insensitive FS should be inside root, got outside=%+v", outside)
		}
	} else {
		// Case-sensitive filesystem (Linux): /.../app is a distinct folder outside /.../App.
		if !isOutside || outside.Path != filepath.Clean(otherFile) {
			t.Fatalf("distinct case folder on case-sensitive FS must be outside root, got (%+v, %v)", outside, isOutside)
		}
	}
}
