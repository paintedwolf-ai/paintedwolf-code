//go:build unix

package toolhost

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type fixtureEntrySnapshot struct {
	mode    fs.FileMode
	size    int64
	modTime int64
	sha256  string
}

func snapshotFixtureTree(t *testing.T, root string) map[string]fixtureEntrySnapshot {
	t.Helper()
	snap := map[string]fixtureEntrySnapshot{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := fixtureEntrySnapshot{
			mode:    info.Mode(),
			size:    info.Size(),
			modTime: info.ModTime().UnixNano(),
		}
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			entry.sha256 = hex.EncodeToString(sum[:])
		}
		snap[rel] = entry
		return nil
	})
	testutil.FailErr(t, "snapshot fixture tree", err)
	return snap
}

// TestPC04AskModeRgIglobNativeZeroExternal verifies through a composed
// read-only profile fixture (CommandReadOnly, distinct from the shipped Ask
// bundle configuration) that rg --iglob and --glob-case-insensitive forms run
// through a completed native rg owner receipt with zero external processes and
// an unchanged fixture tree.
func TestPC04AskModeRgIglobNativeZeroExternal(t *testing.T) {
	f := newComposedProgramFixture(t)
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(f.Dir, "sub"), 0o755))
	testutil.FailErr(t, "seed README.MD", os.WriteFile(filepath.Join(f.Dir, "README.MD"), []byte("Alpha\n"), 0o600))
	testutil.FailErr(t, "seed sub/keep.md", os.WriteFile(filepath.Join(f.Dir, "sub/keep.md"), []byte("Alpha\nalpha\n"), 0o600))
	testutil.FailErr(t, "seed notes.txt", os.WriteFile(filepath.Join(f.Dir, "notes.txt"), []byte("Alpha\n"), 0o600))

	roClasses, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	testutil.FailErr(t, "compile readonly effects", err)
	roBoundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true},
		[]sandbox.ToolProfile{{ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: roClasses}})
	f.Runtime.Boundary = roBoundary
	f.Runtime.Executor = toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(roBoundary), f.Runtime.Registry, "fixture")

	before := snapshotFixtureTree(t, f.Dir)

	for _, tc := range []struct {
		name   string
		source string
		want   []string
	}{
		{"iglob space", "rg --files --iglob '*.md'", []string{"README.MD", "sub/keep.md"}},
		{"iglob equals", "rg --files --iglob=*.md", []string{"README.MD", "sub/keep.md"}},
		{"glob-ci with -l", "rg --glob-case-insensitive -g '*.md' -l Alpha", []string{"README.MD", "sub/keep.md"}},
		{"no-glob-ci restores -g", "rg --glob-case-insensitive -g '*.md' --no-glob-case-insensitive --files", []string{"sub/keep.md"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := callComposedProgram(t, f, tc.source)
			if out.State != "completed" || out.Status != 0 || out.NativeGaps != 0 || out.Refusal != nil {
				t.Fatalf("%s: outcome = %+v", tc.name, out)
			}
			got := strings.Split(strings.TrimSuffix(out.Stdout, "\n"), "\n")
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("%s: stdout lines = %v, want %v", tc.name, got, tc.want)
			}
			var nativeRgReceipts int
			testutil.FailErr(t, "check native rg receipt", f.Database.QueryRowContext(t.Context(),
				`SELECT count(*) FROM invocation_program_executions
				 WHERE program_id=? AND native_command='rg' AND state='completed'
				   AND owner_invoked=1 AND complete=1 AND status_code=0 AND effect_certainty='none'`,
				out.ProgramID).Scan(&nativeRgReceipts))
			if nativeRgReceipts != 1 {
				t.Fatalf("%s: expected 1 completed native rg owner receipt, got %d", tc.name, nativeRgReceipts)
			}
			var externalStarts int
			testutil.FailErr(t, "check external launches", f.Database.QueryRowContext(t.Context(),
				`SELECT count(*) FROM invocation_program_executions WHERE program_id=? AND native_command='external'`,
				out.ProgramID).Scan(&externalStarts))
			if externalStarts != 0 {
				t.Fatalf("%s: expected 0 external launches, got %d", tc.name, externalStarts)
			}
			after := snapshotFixtureTree(t, f.Dir)
			if !maps.Equal(after, before) {
				t.Fatalf("%s: fixture tree mutated: before=%+v after=%+v", tc.name, before, after)
			}
		})
	}
}

// TestPC04ReservedFunctionRejectionAndCorrectedSedFlow verifies that defining a
// reserved native function name refuses before any effect, and a corrected
// submission with valid positional arguments, quoted expansions, and a later
// sed operation completes natively.
func TestPC04ReservedFunctionRejectionAndCorrectedSedFlow(t *testing.T) {
	f := newComposedProgramFixture(t)
	targetPath := filepath.Join(f.Dir, "target.txt")
	testutil.FailErr(t, "seed target", os.WriteFile(targetPath, []byte("old value\n"), 0o600))

	bad := "printf mutated > sentinel.txt\nedit() { printf '%s|%s\n' \"$1\" \"$2\"; }\nedit \"first arg\" \"second arg\"\nsed -i 's/old/new/' target.txt\n"
	raw, err := f.Call(t, t.Context(), bad)
	var code string
	var data map[string]any
	if err != nil {
		reject := toolrejection.AsToolReject(err)
		if reject == nil {
			t.Fatalf("expected ToolReject, got %T (%v)", err, err)
		}
		code, data = reject.Code, reject.Data
	} else {
		outcome := decodeProgramOutcome(t, raw)
		if outcome.State != "rejected" || outcome.Refusal == nil {
			t.Fatalf("expected rejection, got %+v", outcome)
		}
		code, data = outcome.Refusal.Code, outcome.Refusal.Details
	}
	if code != "COMMAND_SYNTAX_UNSUPPORTED" {
		t.Fatalf("code = %q, want COMMAND_SYNTAX_UNSUPPORTED", code)
	}
	if data["parser_kind"] != "reserved_function_name" || data["parser_found"] != "edit" {
		t.Fatalf("rejection data = %+v, want parser_kind=reserved_function_name parser_found=edit", data)
	}
	if data["source_line"] != 2 && data["source_line"] != float64(2) {
		t.Fatalf("source_line = %v, want 2", data["source_line"])
	}
	var children int
	testutil.FailErr(t, "count child executions", f.Database.QueryRowContext(t.Context(),
		`SELECT count(*) FROM invocation_program_executions`).Scan(&children))
	if children != 0 {
		t.Fatalf("refused unit executed %d child(ren)", children)
	}
	if _, err := os.Stat(filepath.Join(f.Dir, "sentinel.txt")); !os.IsNotExist(err) {
		t.Fatalf("refused unit wrote sentinel.txt: %v", err)
	}
	gotBefore, err := os.ReadFile(targetPath)
	testutil.FailErr(t, "read target before", err)
	if string(gotBefore) != "old value\n" {
		t.Fatalf("refused unit mutated target.txt: %q", string(gotBefore))
	}

	// Corrected submission: non-reserved function name, valid positional args and
	// quoted expansions, followed by GNU and BSD in-place sed operations.
	fixed := "apply_note() { printf '%s|%s\n' \"$1\" \"$2\"; }\napply_note \"hello world\" \"two words\"\nsed -i 's/old/mid/' target.txt\nsed -i '' 's/mid/new/' target.txt\n"
	okOut := callComposedProgram(t, f, fixed)
	if okOut.State != "completed" || okOut.Status != 0 || okOut.NativeGaps != 0 || okOut.Refusal != nil {
		t.Fatalf("corrected submission failed: %+v", okOut)
	}
	if okOut.Stdout != "hello world|two words\n" {
		t.Fatalf("corrected stdout = %q, want %q", okOut.Stdout, "hello world|two words\n")
	}
	gotAfter, err := os.ReadFile(targetPath)
	testutil.FailErr(t, "read target after", err)
	if string(gotAfter) != "new value\n" {
		t.Fatalf("target.txt after sed = %q, want %q", string(gotAfter), "new value\n")
	}
}
