package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/guidance"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
)

// What a chat's programs write can be cited by line at once, until the file holds
// something else.
func TestAChatCitesTheLinesItWrote(t *testing.T) {
	a := newWatchApp(t)
	cite := func(path string, line int) string {
		t.Helper()
		ev, err := sessionstore.NewSQL(a.DB).Evidence.LoadLedger(t.Context(), a.session.ID)
		testutil.FailErr(t, "load ledger", err)
		roots := evidence.CitationRoots{Roots: a.context.Source.Roots, ActiveRootID: a.context.Source.ActiveRootID, ProjectDir: a.dir}
		return guidance.FindingCitation(roots, ev, path, line, "")
	}
	for _, statement := range []string{
		`INSERT INTO session_progress(session_id, workflow_run_id, updated_at, document_version, next_item_seq) VALUES (?, '', '2026-01-01T00:00:00Z', 1, 2)`,
		`INSERT INTO session_progress_items(session_id, item_id, ord, state, label) VALUES (?, 'p1', 0, 'pending', 'Write the files')`,
	} {
		_, err := a.DB.ExecContext(t.Context(), statement, a.session.ID)
		testutil.FailErr(t, "seed the plan", err)
	}
	a.run(t, "mkdir -p draft; cat > draft/index.html <<'HTML'\n<html>\n<body></body>\n</html>\nHTML")
	a.python(t, "with open('notes.txt', 'w') as f:\n    f.write('one\\ntwo\\n')\n")
	a.run(t, "sed -i 's/package a/package b/' a.go")
	a.run(t, "printf 'x\\ny\\n' > part.tmp && mv part.tmp moved.txt")
	for path, line := range map[string]int{"draft/index.html": 3, "index.html": 2, "notes.txt": 2, "a.go": 1, "moved.txt": 2} {
		if got := cite(path, line); got == "" {
			t.Errorf("%s:%d was written by the chat and cannot be cited", path, line)
		}
		if got := cite(path, 99); got != "" {
			t.Errorf("%s:99 does not exist and was cited as %s", path, got)
		}
	}
	testutil.FailErr(t, "change the file", os.WriteFile(filepath.Join(a.dir, "notes.txt"), []byte("one\nother\n"), 0o644))
	testutil.FailErr(t, "add a file", os.WriteFile(filepath.Join(a.dir, "theirs.txt"), []byte("one\n"), 0o644))
	for _, path := range []string{"notes.txt", "theirs.txt"} {
		if got := cite(path, 1); got != "" {
			t.Errorf("%s holds what the chat never wrote and was cited as %s", path, got)
		}
	}
}

// The chat's own folders are cited like an attached one, by address or by absolute
// path: the lines that a result showed, and the lines that the chat put there itself.
func TestAChatCitesLinesOfItsOwnFolders(t *testing.T) {
	a := newWatchApp(t)
	cite := func(path string, line int) string {
		t.Helper()
		store := sessionstore.NewSQL(a.DB)
		store.SetDataDir(db.DataDir(a.DB))
		ev, err := store.Evidence.LoadLedger(t.Context(), a.session.ID)
		testutil.FailErr(t, "load ledger", err)
		roots := evidence.CitationRoots{Roots: a.context.Source.Roots, ActiveRootID: a.context.Source.ActiveRootID, ProjectDir: a.dir}
		return guidance.FindingCitation(roots, ev, path, line, "")
	}
	scratch := a.context.Host.SessionScratchDir
	testutil.FailErr(t, "scratch folder", os.MkdirAll(scratch, 0o700))
	testutil.FailErr(t, "a file nobody recorded", os.WriteFile(filepath.Join(scratch, "log.txt"), []byte("one\ntwo\nthree\n"), 0o600))
	a.run(t, "sed -n '2p' $scratch/log.txt")
	a.run(t, "cat > $scratch/plan.md <<'TEXT'\n# Plan\nFirst step\nTEXT")
	for _, spelling := range []string{"$scratch/", "@scratch/", fspath.CanonicalPath(scratch) + "/"} {
		for place, want := range map[string]bool{"log.txt:2": true, "log.txt:3": false, "plan.md:2": true, "plan.md:9": false} {
			name, line, _ := evidence.SplitPathLineToken(place)
			if got := cite(spelling+name, line); strings.HasSuffix(got, fmt.Sprintf(":%d]", line)) != want {
				t.Errorf("%s%s cited as %q, want it to count: %t", spelling, place, got, want)
			}
		}
	}

	raw := a.call(t, "command", "print lines", map[string]any{"command": "printf 'one\ntwo\nthree\n'"})
	var printed struct {
		ProgramID string `json:"program_id"`
	}
	testutil.FailErr(t, "decode "+raw, json.Unmarshal([]byte(raw), &printed))
	name := printed.ProgramID + ".stdout"
	a.run(t, "sed -n '2p' $output/"+name)
	for _, spelling := range []string{"$output/", "@output/", fspath.CanonicalPath(a.context.Host.SessionOutputDir) + "/"} {
		if got := cite(spelling+name, 2); !strings.HasSuffix(got, ":2]") {
			t.Errorf("the shown line of %s%s is cited as %q", spelling, name, got)
		}
		if got := cite(spelling+name, 3); strings.HasSuffix(got, ":3]") {
			t.Errorf("a line of %s%s that nothing showed is cited as %q", spelling, name, got)
		}
	}
}
