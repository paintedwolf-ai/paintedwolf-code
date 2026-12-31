//go:build unix

package toolhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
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
	f.Configure = func(tc *tools.ToolContext) {
		tc.Identity.WorkerJobID, tc.Identity.HandoffSessionID, tc.Identity.HandoffAgentID = "job", "parent", "job"
		tc.Source.WorkerCoord = workers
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
