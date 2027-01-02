package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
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
