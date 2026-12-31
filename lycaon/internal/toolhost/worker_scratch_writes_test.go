//go:build unix

package toolhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// newWorkerPathsFixture runs programs as one worker job whose project files are
// reserved in the real reservation store.
func newWorkerPathsFixture(t *testing.T) (*pathsFixture, *call.SQLManager) {
	t.Helper()
	f := newPathsFixture(t)
	database := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "reservations.db"))
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, f.api.ID, f.api.Path)
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	_, err := database.ExecContext(t.Context(), "UPDATE sessions SET workspace_root_id = ? WHERE id = 'parent'", f.api.ID)
	testutil.FailErr(t, "select folder", err)
	calls := call.NewSQLManager(database)
	workers := workerworkspace.New(nil, nil, nil)
	t.Cleanup(workers.Close)
	workers.SetCalls(calls)
	f.roots = []projectroot.RootRef{f.api}
	f.Configure = func(tc *tools.ToolContext) {
		tc.Identity.WorkerJobID, tc.Identity.HandoffSessionID, tc.Identity.HandoffAgentID = "job", "parent", "job"
		tc.Source.SourceWorkspaceKind, tc.Source.WorkerCoord = api.SourceWorkspaceKindWorker, workers
		tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = f.api.Path, writeLegWorkspace{}
	}
	return f, calls
}

func TestWorkerWritesScratchThroughEveryWriteForm(t *testing.T) {
	const page = "<p>\n<script>\nplay()\n</script>\n</p>\n"
	const lines = `sed -n '/<script>/,/<\/script>/p' page.html`
	for _, dir := range []string{"$scratch", "$TMPDIR", "$api"} {
		for name, form := range map[string]string{
			"redirect":          "echo 'play()' > %",
			"pipeline":          lines + " | grep play > %",
			"edited pipeline":   lines + " | sed '1d;$d' > %",
			"redirected folder": "(cd \"" + dir + "\" && echo 'play()' > game.js)",
			"tee":               "echo 'play()' | tee % >/dev/null",
			"copy":              "echo 'play()' > plain && cp plain %",
		} {
			t.Run(dir+" "+name, func(t *testing.T) {
				f, calls := newWorkerPathsFixture(t)
				testutil.FailErr(t, "write page", os.WriteFile(filepath.Join(f.api.Path, "page.html"), []byte(page), 0o600))
				target := `"` + dir + `/game.js"`
				source := strings.ReplaceAll(form, "%", target)
				if got := f.stdout(t, source+" && cat "+target); got != "play()\n" {
					t.Fatalf("%s wrote %q", source, got)
				}
				held, err := calls.ListActiveReservations(t.Context(), "parent")
				testutil.FailErr(t, "list reservations", err)
				for _, row := range held {
					if dir != "$api" && filepath.Base(row.Path) == "game.js" {
						t.Fatalf("a scratch file was reserved as %q", row.Path)
					}
				}
				folder := map[string]string{"$scratch": f.scratch, "$TMPDIR": enginepaths.ProgramTempUnder(f.scratch), "$api": f.api.Path}[dir]
				if _, err := os.Stat(filepath.Join(folder, "game.js")); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// A worker writes its own session's scratch files, never another session's.
func TestWorkerCannotWriteAnotherSessionsScratch(t *testing.T) {
	f, _ := newWorkerPathsFixture(t)
	state, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve state folder", err)
	t.Setenv("LYCAON_CONFIG_DIR", state)
	f.scratch = enginepaths.SessionScratchUnder(state, f.Session)
	other := enginepaths.SessionScratchUnder(state, "other-worker")
	for _, dir := range []string{enginepaths.ProgramTempUnder(f.scratch), enginepaths.ProgramTempUnder(other)} {
		testutil.FailErr(t, "create scratch", os.MkdirAll(dir, 0o700))
	}
	if got := f.stdout(t, `echo own > "$scratch/note" && cat "$scratch/note"`); got != "own\n" {
		t.Fatalf("own scratch file = %q", got)
	}
	for _, target := range []string{
		filepath.Join(other, "note"),
		filepath.Join(enginepaths.ProgramTempUnder(other), "note"),
		"$scratch/../" + filepath.Base(other) + "/note",
	} {
		for _, form := range []string{`echo taken > "%"`, `echo taken | tee "%"`, `cp "$scratch/note" "%"`} {
			source := strings.ReplaceAll(form, "%", target)
			out, err := f.Call(t, t.Context(), source)
			testutil.FailErr(t, "run program", err)
			if got := decodeProgramOutcome(t, out); got.Status == 0 || got.Stderr == "" {
				t.Errorf("%s: status %d, stderr %q", source, got.Status, got.Stderr)
			}
		}
	}
	for _, path := range []string{filepath.Join(other, "note"), filepath.Join(enginepaths.ProgramTempUnder(other), "note")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s was written: %v", path, err)
		}
	}
}

// failingWorkerCoord fails every write with an error that has no policy code.
type failingWorkerCoord struct{ tools.WorkerWriteCoordinator }

var errWorkerCoordFixture = errors.New("fixture coordination failed")

func (failingWorkerCoord) BeforeWorkerWrite(context.Context, tools.ToolContext, tools.WorkerWriteTarget) error {
	return errWorkerCoordFixture
}

func TestCommandsReportEveryUncodedWriteFailure(t *testing.T) {
	f, _ := newWorkerPathsFixture(t)
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		configure(tc)
		tc.Source.WorkerCoord = failingWorkerCoord{tc.Source.WorkerCoord}
	}
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(f.api.Path, "plain"), []byte("play()\n"), 0o600))
	for name, source := range map[string]string{
		"redirect":       "echo 'play()' > game.js",
		"append":         "echo 'play()' >> game.js",
		"pipeline":       "cat plain | grep play > game.js && cat game.js",
		"group redirect": "{ echo 'play()'; } > game.js",
		"tee":            "echo 'play()' | tee game.js",
		"copy":           "cp plain game.js",
		"move":           "mv plain game.js",
		"edit in place":  "sed -i '' 's/play/stop/' plain",
	} {
		t.Run(name, func(t *testing.T) {
			out, err := f.Call(t, t.Context(), source)
			testutil.FailErr(t, "run program", err)
			got := decodeProgramOutcome(t, out)
			if got.Status == 0 || strings.Count(got.Stderr, errWorkerCoordFixture.Error()) != 1 {
				t.Fatalf("%s: status %d, stderr %q", source, got.Status, got.Stderr)
			}
		})
	}
}
