package shell

import (
	"bytes"
	"context"
	"flag"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

const interruptBefore = 81
const interruptAfter = 82

type publicationProbe struct {
	*testHost
	boundary func(path string, projected int64, commit func() error) error
}

func (p publicationProbe) Open(ctx context.Context, path string, ro bool) (*Lease, error) {
	l, err := p.testHost.Open(ctx, path, ro)
	if err != nil {
		return nil, err
	}
	l.Publish = func(_ context.Context, size int64, commit func() error) error {
		return p.boundary(l.Path, size, commit)
	}
	return l, nil
}

func childPhase() string {
	if args := flag.Args(); len(args) == 2 && args[0] == "publication-child" {
		return args[1]
	}
	return ""
}

func publicationChild(t *testing.T, h *testHost, phase string, exit int) string {
	t.Helper()
	bin, err := os.Executable()
	testutil.FailErr(t, "executable", err)
	testName, _, _ := strings.Cut(t.Name(), "/")
	cmd := exec.CommandContext(t.Context(), bin, "-test.run=^"+testName+"$", "-test.v", "--", "publication-child", phase)
	cmd.Dir = h.dir
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit || t.Context().Err() != nil {
		t.Fatalf("child exit want %d: %v, %s", exit, err, out)
	}
	return string(out)
}

func openChildHost(t *testing.T) *testHost {
	t.Helper()
	dir, err := os.Getwd()
	testutil.FailErr(t, "getwd", err)
	return &testHost{dir: dir, roots: map[string]string{mainPath: "rootA"}, ready: map[string]bool{"rootA": true}}
}

func publicationInvocation(h *testHost) Invocation {
	return Invocation{Broker: h, Budget: h, Args: []string{mainPath}, OperationID: "pending", Binding: "operation-scope", AdmitWrite: func(context.Context, Write) error { return nil }}
}

const pendingUnit = `BEGIN;
CREATE TEMP TABLE scratch(n);
CREATE TABLE added(name TEXT);
INSERT INTO added VALUES('new');
INSERT INTO tasks(note,padding) VALUES('pending',zeroblob(4194304)) RETURNING id;
COMMIT;`

func seedPublication(t *testing.T) *testHost {
	t.Helper()
	h := fixtureHost(t)
	invoke(t, h, "seed", 0, "", mainPath, `BEGIN;
 CREATE TABLE tasks(id INTEGER PRIMARY KEY AUTOINCREMENT,note TEXT,padding BLOB);
 CREATE INDEX by_note ON tasks(note);
 INSERT INTO tasks VALUES(1,'kept',NULL);
 COMMIT`)
	return h
}

// Run the child using a separate test binary invocation. The deliberate
// exit bypasses all deferred closes on either side of the SQLite commit.
func TestProcessLossAtPublication(t *testing.T) {
	if mode := childPhase(); mode != "" {
		h := openChildHost(t)
		in := publicationInvocation(h)
		in.Args = append(in.Args, pendingUnit)
		in.Broker = publicationProbe{h, func(path string, size int64, commit func() error) error {
			info, e := os.Stat(path)
			if e != nil || info.Size() < 1<<20 || info.Size() > size {
				t.Fatalf("expected dirty pages spilled to file %v %v", info, e)
			}
			switch mode {
			case "before":
				os.Exit(interruptBefore)
			case "after":
				if e := commit(); e != nil {
					return e
				}
				os.Exit(interruptAfter)
			}
			t.Fatal("invalid boundary")
			return nil
		}}
		r, err := Run(t.Context(), in)
		t.Fatal("publication boundary not reached", r, err)
	}

	for _, tc := range []struct {
		name string
		exit int
	}{{"before", interruptBefore}, {"after", interruptAfter}} {
		t.Run(tc.name, func(t *testing.T) {
			h := seedPublication(t)
			publicationChild(t, h, tc.name, tc.exit)
			in := publicationInvocation(h)
			before := tc.exit == interruptBefore
			first, e := Receipt(t.Context(), in)
			if before {
				if Kind(e) != Recovery || len(first) != 0 {
					t.Fatalf("read-only hot journal %+v %v", first, e)
				}
			} else if e != nil || len(first) != 1 || first[0].Generation != 2 {
				t.Fatal(first, e)
			}
			expected := "1|kept|\n"
			if !before {
				expected += "2|pending|4194304\n"
			}
			verifyPublication(t, h, expected, before)
			commits, err := Receipt(t.Context(), in)
			if err != nil || !slices.Equal(first, commits) {
				t.Fatal(commits, err)
			}
			in.Args = append(in.Args, pendingUnit)
			var result bytes.Buffer
			in.Stdout = &result
			r, err := Run(t.Context(), in)
			if len(r.Commits) != 1 || r.Commits[0].Generation != 2 {
				t.Fatal(r, err)
			}
			if before {
				if err != nil || result.String() != "2\n" {
					t.Fatal(result.String(), err)
				}
			} else if Kind(err) != AlreadyPublished || result.Len() != 0 || !slices.Equal(r.Commits, first) {
				t.Fatal(result.String(), r, err)
			}
			verifyPublication(t, h, "1|kept|\n2|pending|4194304\n", false)
			t.Logf("child exit=%d prior receipts=%d replay status=%d generation=%d", tc.exit, len(first), r.Status, r.Commits[0].Generation)
		})
	}
}

func verifyPublication(t *testing.T, h *testHost, rows string, rolledBack bool) {
	t.Helper()
	invoke(t, h, "read", 0, rows, mainPath, "SELECT id,note,length(padding) FROM tasks INDEXED BY by_note ORDER BY id")
	invoke(t, h, "temporary", 1, "", "-readonly", mainPath, "SELECT * FROM scratch")
	if rolledBack {
		invoke(t, h, "absent", 1, "", "-readonly", mainPath, "SELECT * FROM added")
	} else {
		invoke(t, h, "added", 0, "new\n", "-readonly", mainPath, "SELECT * FROM added")
	}
}
