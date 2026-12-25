package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/testutil"
)

// endsAt is a context that ends when the save asks it for the n-th time. The
// answer waits until everyone who watches the context has acted on its end, so
// a statement that already took effect still learns that it was stopped.
type endsAt struct {
	context.Context
	left int
	done chan struct{}
}

func newEndsAt(ctx context.Context, n int) *endsAt {
	return &endsAt{Context: ctx, left: n, done: make(chan struct{})}
}

func (c *endsAt) ask() {
	if !insideSave() || c.left == 0 {
		return
	}
	if c.left--; c.left == 0 {
		close(c.done)
		synctest.Wait()
	}
}

// insideSave tells the save's own questions from those of the goroutines that
// the driver starts to watch the context.
func insideSave() bool {
	callers := make([]uintptr, 64)
	frames := runtime.CallersFrames(callers[:runtime.Callers(1, callers)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".saveIn") {
			return true
		}
		if !more {
			return false
		}
	}
}

func (c *endsAt) Err() error {
	c.ask()
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

func (c *endsAt) Done() <-chan struct{} { c.ask(); return c.done }

func openChat(t *testing.T, d *Directory) error {
	t.Helper()
	r := retirementInventory{Inventory{
		Scope: Scope{Project: "project", Session: "chat", Actor: "coordinator"},
		Roots: []Root{{ID: "one", Label: "One", Authority: "v1", Visible: true}},
	}}
	_, err := d.Capture(t.Context(), r, r.Scope)
	return err
}

func saveIn(ctx context.Context, d *Directory) error {
	release, err := d.pin(ctx, true)
	if err == nil {
		release()
	}
	return err
}

// A stop can land wherever a save asks its context. A save that fails then says
// that it was stopped. The chat keeps working: nothing stays attached or open,
// and the next save succeeds.
func TestStoppedSaveLeavesTheChatUsable(t *testing.T) {
	synctest.Test(t, stopSaveEverywhere)
}

func stopSaveEverywhere(t *testing.T) {
	for _, first := range []bool{true, false} {
		stopped := true
		for n := 1; stopped; n++ {
			dir := filepath.Join(t.TempDir(), "private")
			d := NewDirectory(dir, func() error { return os.Mkdir(dir, 0o700) })
			testutil.FailErr(t, "capture", openChat(t, d))
			save := func(ctx context.Context) error { return saveIn(ctx, d) }
			if !first {
				testutil.FailErr(t, "earlier save", save(t.Context()))
			}
			ctx := newEndsAt(t.Context(), n)
			// A save may finish although the stop came; it may not be half done.
			if err := save(ctx); err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("first save %t, stop %d: %v does not say that it was stopped", first, n, err)
			}
			stopped = ctx.left == 0

			var attached int
			testutil.FailErr(t, "list databases", d.ledger.db.QueryRowContext(t.Context(), "SELECT count(*) FROM pragma_database_list WHERE name='durable'").Scan(&attached))
			if attached != 0 {
				t.Errorf("first save %t, stop %d: the file stays attached", first, n)
			}
			if err := save(t.Context()); err != nil {
				t.Errorf("first save %t, stop %d: next save: %v", first, n, err)
			}
			testutil.FailErr(t, "close", d.Close())
		}
	}
}

// Creating the chat's folder or file can fail after it took effect, or before.
// The refusal names the file and keeps the cause. The next save in the same chat
// then succeeds, also once the disk has room again.
func TestFailedCreationDoesNotOutlastItsCause(t *testing.T) {
	failure := errors.New("no space left")
	for name, tc := range map[string]struct {
		create func(dir string) (first error)
		cause  error
	}{
		"folder not created": {func(string) error { return failure }, failure},
		"folder created":     {func(dir string) error { return errors.Join(os.Mkdir(dir, 0o700), failure) }, failure},
		"folder is missing":  {func(string) error { return nil }, os.ErrNotExist},
		"file is not the chat's": {func(dir string) error {
			return errors.Join(os.Mkdir(dir, 0o700), os.Mkdir(filepath.Join(dir, ledgerName), 0o700))
		}, ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "private")
			first := true
			d := NewDirectory(dir, func() error {
				if first {
					first = false
					return tc.create(dir)
				}
				return os.Mkdir(dir, 0o700)
			})
			t.Cleanup(func() { testutil.FailErr(t, "close", d.Close()) })
			testutil.FailErr(t, "capture", openChat(t, d))
<<<<<<< HEAD
			if err := saveIn(t.Context(), d); !errors.Is(err, ErrUnreadable) {
				t.Fatalf("save while the cause lasts: %v", err)
			}
			if _, err := os.Lstat(dir); err == nil {
				testutil.FailErr(t, "give the folder back", os.Chmod(dir, 0o700))
=======
			err := saveIn(t.Context(), d)
			if !errors.Is(err, ErrUnavailable) || !errors.Is(err, tc.cause) || !strings.Contains(err.Error(), ledgerName) {
				t.Fatalf("save while the cause lasts = %v, want one that names the file and keeps %v", err, tc.cause)
>>>>>>> 1a1794e1d80e838ffb395e83dfa209cd81f04ec0
			}
			if info, err := os.Lstat(filepath.Join(dir, ledgerName)); err == nil && info.IsDir() {
				testutil.FailErr(t, "remove what stood there", os.Remove(filepath.Join(dir, ledgerName)))
			}
			testutil.FailErr(t, "next save", saveIn(t.Context(), d))
		})
	}
}

// A chat whose folder is gone says so and works again once it is back.
func TestSaveNamesAMissingFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	d := NewDirectory(dir, func() error { return os.Mkdir(dir, 0o700) })
	t.Cleanup(func() { testutil.FailErr(t, "close", d.Close()) })
	testutil.FailErr(t, "capture", openChat(t, d))
	testutil.FailErr(t, "first save", saveIn(t.Context(), d))
	testutil.FailErr(t, "move the folder away", os.Rename(dir, dir+".away"))
	err := saveIn(t.Context(), d)
	testutil.FailErr(t, "move it back", os.Rename(dir+".away", dir))
	if shell.Kind(err) != shell.Unreadable || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), ledgerName) {
		t.Fatalf("save without the folder = %v, want unreadable error naming the file and what is missing", err)
	}
	testutil.FailErr(t, "next save", saveIn(t.Context(), d))
}

// A process can end at any moment while a chat's first file is created. What is
// then on disk is no file, or the unfinished copy beside it, and the chat starts
// anew from each. Any other ledger that holds nothing usable is refused, because
// it had content once.
func TestRestartAfterUnfinishedCreation(t *testing.T) {
	whole := filepath.Join(t.TempDir(), "whole")
	testutil.FailErr(t, "chat folder", os.Mkdir(whole, 0o700))
	testutil.FailErr(t, "create ledger", createLedger(t.Context(), whole))
	content, err := os.ReadFile(filepath.Join(whole, ledgerName))
	testutil.FailErr(t, "read ledger", err)
	unfinished := "." + ledgerName + ".0123456789abcdef.tmp"
	for name, tc := range map[string]struct {
		files   map[string][]byte
		refused shell.ErrorKind
	}{
		"folder only":               {nil, ""},
		"empty copy":                {map[string][]byte{unfinished: {}}, ""},
		"part of the copy":          {map[string][]byte{unfinished: content[:len(content)/2]}, ""},
		"whole copy, not published": {map[string][]byte{unfinished: content}, ""},
		"published":                 {map[string][]byte{ledgerName: content}, ""},
		"empty file":                {map[string][]byte{ledgerName: {}}, shell.Recovery},
		"empty file and a copy":     {map[string][]byte{ledgerName: {}, unfinished: content}, shell.Recovery},
		"empty beside a database":   {map[string][]byte{ledgerName: {}, "a.sqlite": content}, shell.Recovery},
		"missing beside a database": {map[string][]byte{"a.sqlite": content}, shell.Unreadable},
		"empty with a journal":      {map[string][]byte{ledgerName: {}, ledgerName + "-journal": {1}}, shell.Recovery},
		"no database":               {map[string][]byte{ledgerName: []byte("not a database")}, shell.Unreadable},
		"cut off":                   {map[string][]byte{ledgerName: content[:len(content)/2]}, shell.Unreadable},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "private")
			testutil.FailErr(t, "chat folder", os.Mkdir(dir, 0o700))
			for file, content := range tc.files {
				testutil.FailErr(t, "write "+file, os.WriteFile(filepath.Join(dir, file), content, 0o600))
			}
			d := NewDirectory(dir, nil)
			t.Cleanup(func() { testutil.FailErr(t, "close", d.Close()) })
			err := openChat(t, d)
			if tc.refused != "" {
				if shell.Kind(err) != tc.refused {
					t.Fatalf("%q refusal = %v, want %q", shell.Kind(err), err, tc.refused)
				}
				return
			}
			testutil.FailErr(t, "open", err)
			testutil.FailErr(t, "save", saveIn(t.Context(), d))
			testutil.FailErr(t, "open again", openChat(t, NewDirectory(dir, nil)))
		})
	}
}
