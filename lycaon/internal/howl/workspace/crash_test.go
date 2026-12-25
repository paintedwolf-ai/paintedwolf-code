package workspace_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
)

const crashChild = "crash-child"

func childArgs() []string {
	if args := flag.Args(); len(args) > 1 && args[0] == crashChild {
		return args[1:]
	}
	return nil
}

// childProcess runs this test again in its own process, in dir.
func childProcess(t *testing.T, dir string, args ...string) *exec.Cmd {
	t.Helper()
	bin, err := os.Executable()
	testutil.FailErr(t, "executable", err)
	name, _, _ := strings.Cut(t.Name(), "/")
	cmd := exec.CommandContext(t.Context(), bin, append([]string{"-test.run=^" + name + "$", "--", crashChild}, args...)...)
	cmd.Dir = dir
	return cmd
}

// die ends the process the way a crash does: nothing is closed or undone.
func die() {
	if self, err := os.FindProcess(os.Getpid()); err == nil {
		_ = self.Kill()
	}
	select {}
}

const crashedChat = "crashed"

// The project's own store keeps each folder change before a chat's ledger
// learns of it, so after a crash it is at the last one.
func chatRegistry(generation int64) *registry {
	src, lib := root("a", "src"), root("b", "lib")
	r := roots(src, lib)
	r.Scope.Session = crashedChat
	r.Generation = generation
	if generation >= 2 {
		r.Roots[1].Label, r.Roots[1].Authority = "library", "v2"
		r.Changes = append(r.Changes, workspace.NameChange{ID: "b", Label: "lib", Generation: 2})
	}
	if generation >= 3 {
		r.Roots = r.Roots[:1]
		r.Changes = append(r.Changes, workspace.NameChange{ID: "b", Label: "library", Detached: true, Generation: 3})
	}
	return r
}

func runOn(t *testing.T, f *workspace.Frame, e workspace.Entry, write bool, operation, text string) (string, error) {
	t.Helper()
	in, err := f.ReviewOperand(e, reviewBudget{}, write)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	in.Args, in.OperationID, in.Stdout = append(in.Args, text), operation, &out
	in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
	_, err = shell.Run(t.Context(), in)
	return out.String(), err
}

const seedNotes = "CREATE TABLE note(body); INSERT INTO note VALUES('kept');"

// liveChat goes through every operation that writes a chat's ledger.
func liveChat(t *testing.T, dir string) {
	ctx := t.Context()
	d := workspace.NewDirectory(dir, nil)
	defer d.Close()
	var f *workspace.Frame
	capture := func(generation int64) {
		r := chatRegistry(generation)
		var err error
		f, err = d.Capture(ctx, r, r.Scope)
		testutil.FailErr(t, "capture", err)
		for _, e := range f.Entries() {
			if _, err := runOn(t, f, e, true, fmt.Sprint("seed-", e.Name), seedNotes); err != nil && shell.Kind(err) != shell.UnknownObject && generation == 1 {
				t.Fatalf("seed %s: %v", e.Name, err)
			}
		}
	}
	capture(1)
	capture(2)
	src := f.Entries()[0]
	reviews, err := f.Reviews(src.Key, reviewBudget{}, smallEdit)
	testutil.FailErr(t, "reviews", err)
	requests := []relation.Intent{renameIntent(t, src.Key, "x", "Y"), renameIntent(t, src.Key, "y", "Z")}
	testutil.FailErr(t, "admit", reviews.Admit(ctx, requests))
	if left := reviews.Enqueue(ctx, requests); len(left) != 0 {
		t.Fatal(left)
	}
	items, err := reviews.List(ctx)
	testutil.FailErr(t, "list", err)
	for i, item := range items {
		_, err := reviews.Decide(ctx, item.Intent.PlanID, item.Digest, i == 0, func(_ context.Context, _ relation.Intent, _ relation.Preview, _ []string, prepared func([]string) error) ([]workspace.FileResult, error) {
			return []workspace.FileResult{workspace.FileSaved}, prepared([]string{"journal"})
		})
		testutil.FailErr(t, "decide", err)
	}
	export := workspace.ArchiveRequest{Action: "export", Mode: "inspect", Table: "note", OperationID: "export"}
	in, err := f.ReviewOperand(src, reviewBudget{}, false)
	testutil.FailErr(t, "operand", err)
	meta, err := shell.Inspect(ctx, in)
	testutil.FailErr(t, "inspect", err)
	export.Generation = meta.Generation
	inspected, err := f.Archive(ctx, src, reviewBudget{}, export)
	testutil.FailErr(t, "inspect archive", err)
	export.Mode, export.Digest = "apply", inspected.Digest
	_, err = f.Archive(ctx, src, reviewBudget{}, export)
	testutil.FailErr(t, "seal archive", err)
	capture(3)
}

// Whatever ledger write a process dies in, the next one reads every database
// of the chat at once, without writing first, and can go on writing.
func TestChatSurvivesDeathAtEveryLedgerWrite(t *testing.T) {
	if args := childArgs(); args != nil {
		nth, err := strconv.Atoi(args[1])
		testutil.FailErr(t, "write", err)
		var writes atomic.Int64
		sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, dsn string) error {
			if args[0] == "spilled" && strings.Contains(dsn, "bindings.sqlite") {
				if _, err := conn.ExecContext(context.Background(), "PRAGMA cache_size=1; PRAGMA cache_spill=1", nil); err != nil {
					return err
				}
			}
			conn.(sqlite.HookRegisterer).RegisterCommitHook(func() int32 {
				if writes.Add(1) == int64(nth) {
					die()
				}
				return 0
			})
			return nil
		})
		dir, err := os.Getwd()
		testutil.FailErr(t, "folder", err)
		liveChat(t, dir)
		return
	}
	for _, mode := range []string{"unsynced", "spilled"} {
		t.Run(mode, func(t *testing.T) {
			leftovers := 0
			var saved map[string]workspace.ReviewState
			for nth := 1; ; nth++ {
				dir := t.TempDir()
				out, err := childProcess(t, dir, mode, strconv.Itoa(nth)).CombinedOutput()
				var exit *exec.ExitError
				if err != nil && (!errors.As(err, &exit) || exit.Success() || bytes.Contains(out, []byte("FAIL"))) {
					t.Fatalf("write %d: %v\n%s", nth, err, out)
				}
				ledger := filepath.Join(dir, "bindings.sqlite")
				if _, err := os.Lstat(ledger + "-journal"); err == nil {
					leftovers++
				}
				now := verifyChat(t, dir, nth)
				for plan, was := range saved {
					if progress(now[plan]) < progress(was) {
						t.Fatalf("write %d: proposal %s was %q, now %q", nth, plan, was, now[plan])
					}
				}
				saved = now
				if err == nil {
					if ends := slices.Sorted(maps.Values(saved)); !slices.Equal(ends, []workspace.ReviewState{workspace.ReviewApplied, workspace.ReviewCanceled}) {
						t.Fatalf("proposals ended %v", ends)
					}
					t.Logf("%d ledger writes, %d journals left over", nth-1, leftovers)
					break
				}
			}
			if leftovers == 0 {
				t.Fatal("no process died inside a write")
			}
		})
	}
}

// progress orders the states liveChat takes a proposal through.
func progress(state workspace.ReviewState) int {
	switch state {
	case workspace.ReviewPending:
		return 1
	case workspace.ReviewReady:
		return 2
	case workspace.ReviewApplying:
		return 3
	case workspace.ReviewApplied, workspace.ReviewCanceled:
		return 4
	default:
		return 0
	}
}

// verifyChat opens what a process left behind, uses it, and returns the
// proposals it saved.
func verifyChat(t *testing.T, dir string, nth int) map[string]workspace.ReviewState {
	t.Helper()
	saved := map[string]workspace.ReviewState{}
	ctx := t.Context()
	r := chatRegistry(3)
	if _, err := workspace.RestoreDirectory(ctx, dir, r.Scope.Project, r.Scope.Session); err != nil {
		t.Fatalf("write %d: name: %v", nth, err)
	}
	d := workspace.NewDirectory(dir, nil)
	defer d.Close()
	f, err := d.Capture(ctx, r, r.Scope)
	if err != nil {
		t.Fatalf("write %d: capture: %v", nth, err)
	}
	for _, write := range []bool{false, true} {
		for _, e := range f.Entries() {
			saved, err := runOn(t, f, e, write, "", "SELECT name FROM sqlite_schema WHERE name='note'")
			if err != nil {
				t.Fatalf("write %d: %s write=%t: %v", nth, e.Name, write, err)
			}
			if saved != "" {
				if body, err := runOn(t, f, e, write, "", "SELECT body FROM note"); err != nil || body != "kept\n" {
					t.Fatalf("write %d: %s holds %q %v", nth, e.Name, body, err)
				}
			}
		}
	}
	for _, e := range f.Entries() {
		if _, err := runOn(t, f, e, true, "again", "CREATE TABLE later(n)"); err != nil {
			t.Fatalf("write %d: %s cannot be written: %v", nth, e.Name, err)
		}
		reviews, err := f.Reviews(e.Key, reviewBudget{}, smallEdit)
		testutil.FailErr(t, "reviews", err)
		maps.Copy(saved, proposalStates(t, reviews))
		if err := enqueue(ctx, reviews, renameIntent(t, e.Key, "after", "Y")); err != nil {
			t.Fatalf("write %d: proposal: %v", nth, err)
		}
	}
	return saved
}

// An unfinished write of a process that still runs is busy, and the same write
// of one that died is undone. That holds for a database and for the ledger, and
// a read-only request is enough.
func TestOnlyADeadWriterIsUndone(t *testing.T) {
	if args := childArgs(); args != nil {
		db, err := sql.Open("sqlite", args[0]+"?_pragma=cache_size(1)")
		testutil.FailErr(t, "open", err)
		tx, err := db.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin", err)
		for i := range 40 {
			_, err := tx.ExecContext(t.Context(), fmt.Sprintf("CREATE TABLE half_%d(n)", i))
			testutil.FailErr(t, "write", err)
		}
		fmt.Println("writing")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	for _, target := range []string{"ledger", "database"} {
		t.Run(target, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			r := chatRegistry(1)
			d := workspace.NewDirectory(dir, nil)
			f, err := d.Capture(ctx, r, r.Scope)
			testutil.FailErr(t, "capture", err)
			e := f.Entries()[0]
			_, err = runOn(t, f, e, true, "seed", seedNotes)
			testutil.FailErr(t, "seed", err)
			testutil.FailErr(t, "close", d.Close())
			path := filepath.Join(dir, "bindings.sqlite")
			if target == "database" {
				path = filepath.Join(dir, e.Key+".sqlite")
			}
			child := childProcess(t, dir, path)
			stdin, err := child.StdinPipe()
			testutil.FailErr(t, "stdin", err)
			defer stdin.Close()
			stdout, err := child.StdoutPipe()
			testutil.FailErr(t, "stdout", err)
			testutil.FailErr(t, "start", child.Start())
			if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "writing\n" {
				t.Fatalf("child: %q %v", line, err)
			}
			if _, err := os.Lstat(path + "-journal"); err != nil {
				t.Fatal("no unfinished write", err)
			}
			read := func() (string, error) {
				d := workspace.NewDirectory(dir, nil)
				defer d.Close()
				f, err := d.Capture(ctx, r, r.Scope)
				if err != nil {
					return "", err
				}
				return runOn(t, f, e, false, "", "SELECT body FROM note")
			}
			if got, err := read(); got != "" || shell.Kind(err) != shell.Busy {
				t.Fatalf("while it writes: %q %v", got, err)
			}
			testutil.FailErr(t, "kill", child.Process.Kill())
			_ = child.Wait()
			if got, err := read(); got != "kept\n" || err != nil {
				t.Fatalf("after it died: %q %v", got, err)
			}
			if _, err := os.Lstat(path + "-journal"); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("journal is still there", err)
			}
		})
	}
}
