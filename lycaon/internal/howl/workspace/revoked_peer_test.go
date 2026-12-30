package workspace_test

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testutil"
)

// steps hands a script over one statement at a time and calls before when the
// host asks for the statement with that index.
type steps struct {
	statements []string
	next       int
	before     func(int)
}

func (s *steps) Read(p []byte) (int, error) {
	s.before(s.next)
	if s.next == len(s.statements) {
		return 0, io.EOF
	}
	n := copy(p, s.statements[s.next]+"\n")
	s.next++
	return n, nil
}

// A copy from an attached folder's database is saved only when the folder is
// still held at the commit. Losing it at any earlier statement, inside a
// savepoint included, saves nothing and returns every reservation.
func TestLosingAnAttachedFolderSavesNoCopy(t *testing.T) {
	ctx := t.Context()
	budget := new(testBudget)
	d := workspace.NewDirectory(t.TempDir(), nil)
	t.Cleanup(func() { testutil.FailErr(t, "close", d.Close()) })
	r := roots(root("a", "main"), root("b", "peer"))
	open := func(index int) shell.Invocation {
		t.Helper()
		f, err := d.Capture(ctx, r, r.Scope)
		testutil.FailErr(t, "capture", err)
		in, err := operand(t, f, f.Entries()[index], budget, true)
		testutil.FailErr(t, "open", err)
		return in
	}
	seed := open(1)
	frame, err := d.Capture(ctx, r, r.Scope)
	testutil.FailErr(t, "peer namespace", err)
	peer := "@" + frame.Namespace() + "/" + filepath.Base(seed.Args[0])
	seed.OperationID, seed.Args = "seed", append(seed.Args, "CREATE TABLE saved(i); INSERT INTO saved VALUES(7)")
	if out, err := shell.Run(ctx, seed); err != nil || out.Status != 0 {
		t.Fatalf("seed %+v %v", out, err)
	}
	for name, script := range map[string][]string{
		"alone":       {"ATTACH '" + peer + "' AS peer;", "CREATE TABLE copied AS SELECT i FROM peer.saved;"},
		"transaction": {"ATTACH '" + peer + "' AS peer;", "BEGIN;", "SAVEPOINT s;", "CREATE TABLE copied AS SELECT i FROM peer.saved;", "RELEASE s;", "COMMIT;"},
	} {
		for lost := range len(script) + 1 {
			t.Run(fmt.Sprintf("%s/%d", name, lost), func(t *testing.T) {
				r.Roots[1].Visible = true
				in := open(0)
				in.OperationID = strings.ReplaceAll(t.Name(), "/", "-")
				in.Stdin = &steps{statements: script, before: func(i int) {
					if i == lost {
						r.Roots[1].Visible = false
					}
				}}
				out, err := shell.Run(ctx, in)
				kept := lost == len(script)
				wantCommits := 0
				if kept {
					wantCommits = 1
				}
				if (err == nil) != kept || (out.Status == 0) != kept || len(out.Commits) != wantCommits {
					t.Fatalf("status %d commits %d (want %d) err %v", out.Status, len(out.Commits), wantCommits, err)
				}
				r.Roots[1].Visible = true
				var rows bytes.Buffer
				check := open(0)
				check.OperationID, check.Stdout = in.OperationID+"-check", &rows
				check.Args = []string{filepath.Clean(check.Args[0]), "SELECT count(*) FROM sqlite_schema WHERE name='copied'; DROP TABLE IF EXISTS copied"}
				_, err = shell.Run(ctx, check)
				testutil.FailErr(t, "look for the copy", err)
				if want := map[bool]string{true: "1\n", false: "0\n"}[kept]; rows.String() != want || budget.held != 0 {
					t.Fatalf("copies %q, want %q, held %d", rows.String(), want, budget.held)
				}
			})
		}
	}
}
