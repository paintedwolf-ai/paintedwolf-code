//go:build linux || darwin

package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// projectReads are ways a program can learn what its project holds.
var projectReads = []string{
	`source secret.sh`,
	`source -- "$PROJECT/secret.sh"`,
	`cat secret.sh`,
	`cat "$PROJECT/secret.sh"`,
	`cat < secret.sh`,
	`cat <(cat secret.sh)`,
	`sqlite3 "$db/records.db" "SELECT '$(< secret.sh)'"`,
	`for f in *; do sqlite3 "$db/records.db" "SELECT '$f'"; done`,
	`for f in "$PROJECT"/*; do sqlite3 "$db/records.db" "SELECT '$f'"; done`,
	`[[ -f secret.sh ]] && sqlite3 "$db/records.db" 'SELECT 1'`,
	`[[ -s "$PROJECT/secret.sh" ]] && sqlite3 "$db/records.db" 'SELECT 1'`,
	`[[ secret.sh -nt other.txt ]] && sqlite3 "$db/records.db" 'SELECT 1'`,
	`test -f secret.sh && sqlite3 "$db/records.db" 'SELECT 1'`,
	`[ -d "$PROJECT/sub" ] && sqlite3 "$db/records.db" 'SELECT 1'`,
	`cd sub && sqlite3 "$db/records.db" 'SELECT 1'`,
	`read -r line < secret.sh; sqlite3 "$db/records.db" "SELECT '$line'"`,
	`while read -r line; do sqlite3 "$db/records.db" "SELECT '$line'"; done < secret.sh`,
	`sed -n p secret.sh`,
	`sed -n 'r secret.sh' "$SKILL"`,
	`head -n 1 "$SKILL" secret.sh`,
	`sqlite3 secret.sh 'SELECT 1'`,
	`sqlite3 "$db/records.db" '.read secret.sh'`,
	`sqlite3 "$db/records.db" "ATTACH 'secret.sh' AS s"`,
	`sqlite3 "$db/records.db" "SELECT readfile('secret.sh')"`,
	`realpath secret.sh`,
	`ls`,
}

// otherEffects are ways a program can write, start or keep something.
var otherEffects = []string{
	`sqlite3 "$db/records.db" 'SELECT 1' > made.txt`,
	`sqlite3 "$db/records.db" 'SELECT 1' >> secret.sh`,
	`sqlite3 "$db/records.db" 'SELECT 1' 2> made.txt`,
	`cat "$SKILL" > "$scratch/made.txt"`,
	`sqlite3 "$db/records.db" 'SELECT 1' &`,
	`{ sqlite3 "$db/records.db" 'SELECT 1'; } & wait`,
	`nohup sqlite3 "$db/records.db" 'SELECT 1'`,
	`touch made.txt`,
	`python3 -c 'print(1)'`,
	`sh -c 'cat secret.sh'`,
	`env cat secret.sh`,
	`curl http://127.0.0.1:9/`,
	`git status`,
}

// A reader limited to records gets the same answer whatever its project holds,
// and leaves nothing behind.
func TestRecordsOnlyReaderCannotReachItsProject(t *testing.T) {
	f, _, frame, launches := recordsFixture(t, []string{"root"})
	skill := filepath.Join(t.TempDir(), "guide", "SKILL.md")
	testutil.FailErr(t, "create skill", os.MkdirAll(filepath.Dir(skill), 0o700))
	testutil.FailErr(t, "write skill", os.WriteFile(skill, []byte("line-one\nline-two\n"), 0o600))
	profile := sandbox.ToolProfile{
		ID: "fixture", Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects(),
		Records: recordrelations.Kinds(), CommandScope: recordrelations.CommandScopeRecords,
	}
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{profile} })
	t.Cleanup(func() { f.Boundary.SetProfileSource(nil) })
	project := t.TempDir()
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Host.Databases = frame
		tc.Files.ReadRoots = []string{filepath.Dir(skill)}
		tc.Source.Roots = []projectroot.RootRef{{ID: "r1", Label: "root", Path: project, IsPrimary: true}}
	}

	type answer struct {
		status         int
		stdout, stderr string
		refusal        string
		jobs           int
	}
	ask := func(t *testing.T, script string) answer {
		t.Helper()
		raw, err := f.Call(t, t.Context(), strings.NewReplacer("$PROJECT", project, "$SKILL", skill).Replace(script))
		// A program refused as a whole never starts.
		var reject *toolrejection.ToolReject
		if errors.As(err, &reject) {
			return answer{refusal: reject.Code.String()}
		}
		testutil.FailErr(t, "run program", err)
		var got command.ProgramOutcome
		testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &got))
		out := answer{status: got.Status, stdout: got.Stdout, stderr: got.Stderr, jobs: len(got.BackgroundJobs)}
		if got.Refusal != nil {
			out.refusal = got.Refusal.Code
		}
		if got.CompletedEffects != 0 || len(got.ChangedFiles) != 0 {
			t.Errorf("%s: %d effects, changed %v", script, got.CompletedEffects, got.ChangedFiles)
		}
		return out
	}
	fill := func(files map[string]string) {
		entries, err := os.ReadDir(project)
		testutil.FailErr(t, "list project", err)
		for _, entry := range entries {
			testutil.FailErr(t, "clear project", os.RemoveAll(filepath.Join(project, entry.Name())))
		}
		for name, body := range files {
			testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(project, name)), 0o700))
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(project, name), []byte(body), 0o600))
		}
	}

	filled := map[string]string{"secret.sh": "SECRET_LINE=1\n", "other.txt": "other\n", "sub/inner.txt": "inner\n"}
	for i, script := range slices.Concat(projectReads, otherEffects) {
		t.Run(script, func(t *testing.T) {
			fill(nil)
			empty := ask(t, script)
			fill(filled)
			full := ask(t, script)
			if empty != full {
				t.Errorf("the answer depends on the project:\nempty: %+v\n full: %+v", empty, full)
			}
			if i >= len(projectReads) && full.refusal == "" || full.jobs != 0 {
				t.Errorf("the program was not refused: %+v", full)
			}
			found := map[string]string{}
			testutil.FailErr(t, "walk project", filepath.WalkDir(project, func(path string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				body, err := os.ReadFile(path)
				rel, _ := filepath.Rel(project, path)
				found[filepath.ToSlash(rel)] = string(body)
				return err
			}))
			for name, body := range found {
				if filled[name] != body {
					t.Errorf("the program changed %s to %q", name, body)
				}
			}
			if len(found) != len(filled) {
				t.Errorf("the program changed the project's files: %v", found)
			}
		})
	}
	if launches.Load() != 0 {
		t.Errorf("%d processes were launched", launches.Load())
	}
	for script, want := range map[string]string{
		`sqlite3 "$db/records.db" 'SELECT 1'`: "1\n",
		`cat "$SKILL"`:                        "line-one\nline-two\n",
		`head -n 1 < "$SKILL"`:                "line-one\n",
		`sed -n 2p "$SKILL"`:                  "line-two\n",
	} {
		if got := ask(t, script); got.status != 0 || got.stdout != want {
			t.Errorf("%s = %+v, want %q", script, got, want)
		}
	}
}
