package toolhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestDatabaseAddressSpellings(t *testing.T) {
	for _, state := range []string{"available", "unreadable"} {
		t.Run(state, func(t *testing.T) {
			f, _, frame, launches := recordsFixture(t, []string{"project"})
			normal := policycode.CommandDatabaseOperandProtected
			if state == "unreadable" {
				configure := f.Configure
				f.Configure = func(tc *tools.ToolContext) {
					configure(tc)
					tc.Host.Databases = nil
					tc.Host.DatabaseFault = workspace.ErrUnreadable
				}
				normal = policycode.CommandDatabaseStateUnverified
			}
			var tc tools.ToolContext
			f.Configure(&tc)
			label := "@" + frame.Namespace()
			for _, prefix := range []string{
				label, "/" + label, strings.ToUpper(label), "file:" + label,
				"file:///" + label, "file://localhost/" + label, "file:%40" + frame.Namespace(), "$" + frame.Namespace(),
			} {
				want := normal
				if state == "available" && prefix == "file:///"+label {
					// Repeated leading separators are a managed but noncanonical address.
					want = policycode.CommandDatabaseNameUnknown
				}
				if state == "unreadable" {
					_, err := projectpaths.NewProgramPaths(t.Context(), f.Boundary, tc, prefix)
					reject := toolrejection.AsToolReject(err)
					if reject == nil || reject.Code != want || reject.Data["database_reason"] != string(shell.Unreadable) {
						t.Errorf("cwd %q: %v", prefix, err)
					}
				}
				for _, name := range []string{"cat", "yq"} {
					script := name + " \"" + prefix + "/project.db\""
					out := callComposedProgram(t, f, script)
					if out.Refusal == nil || out.Refusal.Code != want.String() || out.Status == 0 || out.CompletedEffects != 0 || out.Stdout != "" ||
						state == "unreadable" && out.Refusal.Details["database_reason"] != string(shell.Unreadable) {
						t.Errorf("%s: status=%d stop=%s refusal=%+v", script, out.Status, out.StopCode, out.Refusal)
					}
				}
			}
			testutil.FailErr(t, "write local input", os.WriteFile(filepath.Join(f.Dir, "input.yaml"), []byte("answer: 42\n"), 0o600))
			if out := callComposedProgram(t, f, "yq '.answer' input.yaml"); out.Status != 0 || out.Stdout != "42\n" || launches.Load() != 0 {
				t.Fatalf("ordinary expression: stdout=%q status=%d launches=%d", out.Stdout, out.Status, launches.Load())
			}
		})
	}
}

func TestPatchSelectsBasenameOnlyForKnownMissingDirectory(t *testing.T) {
	for _, tc := range []struct {
		name, args, parent string
		applied            bool
	}{
		{"database", "", "@db", false},
		{"database under directory", "-d sub", "@db", false},
		{"unreadable parent", "", strings.Repeat("x", 300), false},
		{"absent", "", "missing", true},
		{"ordinary file", "", "other.txt", true},
		{"strip", "-p1", "@db", true},
		{"explicit target", "project.db", "@db", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _, _ := recordsFixture(t, []string{"project"})
			dir := f.Dir
			if tc.args == "-d sub" {
				dir = filepath.Join(dir, "sub")
				testutil.FailErr(t, "create patch directory", os.Mkdir(dir, 0o700))
			}
			dest := filepath.Join(dir, "project.db")
			testutil.FailErr(t, "create same-name file", os.WriteFile(dest, []byte("old\n"), 0o600))
			testutil.FailErr(t, "create non-directory", os.WriteFile(filepath.Join(dir, "other.txt"), []byte("ordinary\n"), 0o600))
			path := tc.parent + "/project.db"
			script := "patch " + tc.args + " <<'END'\n--- " + path + "\n+++ " + path + "\n@@ -1 +1 @@\n-old\n+new\nEND\n"
			out := callComposedProgram(t, f, script)
			got, err := os.ReadFile(dest)
			testutil.FailErr(t, "read same-name file", err)
			want := "old\n"
			if tc.applied {
				want = "new\n"
			}
			if string(got) != want || (out.Status == 0) != tc.applied || !tc.applied && (out.CompletedEffects != 0 || out.UncertainEffects != 0) {
				t.Errorf("same-name file=%q status=%d effects=%d stderr=%q refusal=%+v", got, out.Status, out.CompletedEffects, out.Stderr, out.Refusal)
			}
		})
	}
}
