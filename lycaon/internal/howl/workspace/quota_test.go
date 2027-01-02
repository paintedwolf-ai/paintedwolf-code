package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSessionPublicationBoundary(t *testing.T) {
	dir := t.TempDir()
	d := NewDirectory(dir, nil)
	publish := func(ctx context.Context, key string, n int64, commit func() error) error {
		release, err := d.acquire(ctx, key)
		if err != nil {
			return err
		}
		defer release()
		return d.publish(ctx, key, n, commit)
	}
	grow := func(key string, size int64) error {
		f, err := os.Create(filepath.Join(dir, key+".sqlite"))
		if err != nil {
			return err
		}
		return errors.Join(f.Truncate(size), f.Close())
	}
	// Four unrelated actors occupy all but one root's quota. Free pages and
	// retired files remain charged after reopening the directory.
	for _, name := range []string{"A", "B", "C", "D"} {
		if err := grow(name, (SessionBytes-shell.RootBytes)/4); err != nil {
			testutil.FailErr(t, "grow", err)
		}
	}
	entered, proceed := make(chan struct{}), make(chan struct{})
	leftDone := make(chan error, 1)
	rightDone := make(chan error, 1)
	go func() {
		leftDone <- publish(t.Context(), "left", shell.RootBytes, func() error {
			close(entered)
			<-proceed
			return grow("left", shell.RootBytes)
		})
	}()
	select {
	case <-entered:
	case err := <-leftDone:
		t.Fatalf("first publication ended before its commit: %v", err)
	}
	// The second writer asks for its bytes while the first still commits.
	go func() {
		rightDone <- publish(t.Context(), "right", 1, func() error { return errors.New("stale admission") })
	}()
	testutil.WaitForMutexWaiter(t, "second writer waits for the first", "(*Directory).acquire(", func() bool { return len(rightDone) > 0 })
	close(proceed)
	a, b := <-leftDone, <-rightDone
	if a != nil && b != nil || !errors.Is(errors.Join(a, b), shell.ErrQuota) {
		t.Fatalf("publication race %v %v", a, b)
	}
	d = NewDirectory(dir, nil)
	prevent := func() error { t.Fatal("disallowed publication"); return nil }
	if err := publish(t.Context(), "new", 1, prevent); !errors.Is(err, shell.ErrQuota) {
		t.Fatalf("unexpected quota result: %v", err)
	}
	if err := publish(t.Context(), "left", shell.RootBytes+1, prevent); !errors.Is(err, shell.ErrQuota) {
		t.Fatalf("unexpected quota result: %v", err)
	}
	if err := publish(t.Context(), "left", shell.RootBytes, func() error { return nil }); err != nil {
		testutil.FailErr(t, "publish", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := publish(ctx, "left", 1, prevent); !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected quota result: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, "A.sqlite"), filepath.Join(dir, "peer.sqlite")); err != nil {
		testutil.FailErr(t, "symlink", err)
	}
	d = NewDirectory(dir, nil)
	if err := publish(t.Context(), "left", 1, prevent); err == nil {
		t.Fatal("symlink")
	}
}

func TestRetiredBytesAndJournalChurn(t *testing.T) {
	dir := t.TempDir()
	d := NewDirectory(dir, nil)
	for i := range 128 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("retired-%d.sqlite", i)), make([]byte, 4096), 0600); err != nil {
			testutil.FailErr(t, "write file", err)
		}
	}
	for i := range 64 {
		if i == 1 {
			// A retired root stays charged until a new inventory replaces the first.
			testutil.FailErr(t, "move retired root", os.Rename(filepath.Join(dir, "retired-0.sqlite"), filepath.Join(dir, "retired-0.away")))
		}
		n := int64(4096 * (1 + i%2))
		release, err := d.acquire(t.Context(), "current")
		testutil.FailErr(t, "acquire", err)
		if _, err := d.acquire(t.Context(), "current"); !errors.Is(err, ErrBusy) {
			t.Fatalf("unexpected quota result: %v", err)
		}
		if d.usage.reserved < shell.RootBytes {
			t.Fatal("missing journal reservation")
		}
		if err = d.publish(t.Context(), "current", n, func() error { return os.WriteFile(filepath.Join(dir, "current.sqlite"), make([]byte, n), 0600) }); err != nil {
			testutil.FailErr(t, "publish", err)
		}
		release()
		if d.usage.total != 128*4096+n || d.usage.reserved != 0 {
			t.Fatalf("size=%d reservations=%d", d.usage.total, d.usage.reserved)
		}
	}
	var active []func()
	for i := range 3 {
		done, err := d.acquire(t.Context(), fmt.Sprint(i))
		testutil.FailErr(t, "acquire", err)
		active = append(active, done)
	}
	if _, err := d.acquire(t.Context(), "overflow"); !errors.Is(err, ErrBusy) || errors.Is(err, shell.ErrQuota) || shell.Kind(err) != shell.Busy {
		t.Fatalf("a writer waiting for others: %v", err)
	}
	active[0]()
	waited, err := d.acquire(t.Context(), "overflow")
	testutil.FailErr(t, "acquire after one finished", err)
	active[0] = waited
	for _, done := range active {
		done()
	}
	if d.usage.reserved != 0 {
		t.Fatal(d.usage.reserved)
	}
}

// Recovery takes a root file as it finds it. A file that left or came back
// changes no other root's writer and no later writer of its own.
func TestHoldRootLeavesOtherWritersAlone(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "restrict directory", os.Chmod(dir, 0o700))
	d := NewDirectory(dir, nil)
	// A directory that holds roots always holds the ledger that names them.
	d.mu.Lock()
	err := d.open(t.Context())
	d.mu.Unlock()
	testutil.FailErr(t, "open directory", err)
	unpin, err := d.pin(t.Context(), true)
	testutil.FailErr(t, "create ledger", err)
	defer unpin()
	path := filepath.Join(dir, "moved.sqlite")
	testutil.FailErr(t, "write root", os.WriteFile(path, make([]byte, 4096), 0o600))
	release, err := d.acquire(t.Context(), "live")
	testutil.FailErr(t, "acquire live root", err)
	defer release()
	publish := func(n int64) {
		t.Helper()
		testutil.FailErr(t, "publish beside recovery", d.publish(t.Context(), "live", n, func() error {
			return os.WriteFile(filepath.Join(dir, "live.sqlite"), make([]byte, n), 0o600)
		}))
	}
	testutil.FailErr(t, "move root away", os.Rename(path, path+".away"))
	if held, err := d.HoldRoot(t.Context(), "moved"); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			held.Release()
		}
		t.Fatalf("holding a root that is not there: %v", err)
	}
	publish(4096)
	testutil.FailErr(t, "return root", os.Rename(path+".away", path))
	held, err := d.HoldRoot(t.Context(), "moved")
	testutil.FailErr(t, "hold returned root", err)
	if _, err := d.acquire(t.Context(), "moved"); !errors.Is(err, ErrBusy) {
		t.Fatalf("writer beside recovery: %v", err)
	}
	held.Release()
	publish(8192)
	again, err := d.acquire(t.Context(), "moved")
	testutil.FailErr(t, "write the returned root", err)
	again()
	if d.usage.total != 4096+8192 {
		t.Fatalf("total %d", d.usage.total)
	}
}

// Releasing a lease only books 0 when the file does not exist; a
// non-regular file or an Lstat error makes the inventory unknown so the chat
// cannot exceed its quota.
func TestRecoveryUnknownInventoryOnNonRegularOrLstatError(t *testing.T) {
	t.Run("non-regular file", func(t *testing.T) {
		dir := t.TempDir()
		d := NewDirectory(dir, nil)
		path := filepath.Join(dir, "root.sqlite")
		testutil.FailErr(t, "write root", os.WriteFile(path, make([]byte, 8192), 0o600))
		release, err := d.claimRecovery(t.Context(), "root")
		testutil.FailErr(t, "acquire", err)
		testutil.FailErr(t, "remove root", os.Remove(path))
		testutil.FailErr(t, "replace with symlink", os.Symlink(filepath.Join(dir, "elsewhere"), path))
		release()
		if d.usage.files != nil {
			t.Fatalf("inventory remained known (%v) after non-regular file", d.usage.files)
		}
	})

	t.Run("lstat error", func(t *testing.T) {
		parent := t.TempDir()
		dir := filepath.Join(parent, "roots")
		testutil.FailErr(t, "create roots", os.Mkdir(dir, 0o700))
		d := NewDirectory(dir, nil)
		path := filepath.Join(dir, "root.sqlite")
		testutil.FailErr(t, "write root", os.WriteFile(path, make([]byte, 8192), 0o600))
		release, err := d.claimRecovery(t.Context(), "root")
		testutil.FailErr(t, "acquire reader", err)
		// A non-directory parent makes Lstat fail even for a privileged process.
		testutil.FailErr(t, "move directory", os.Rename(dir, dir+".away"))
		testutil.FailErr(t, "block directory", os.WriteFile(dir, nil, 0o600))
		release()
		testutil.FailErr(t, "remove obstruction", os.Remove(dir))
		testutil.FailErr(t, "restore directory", os.Rename(dir+".away", dir))
		testutil.FailErr(t, "resize root", os.Truncate(path, 16384))
		for i := range 4 {
			peer := filepath.Join(dir, fmt.Sprintf("peer-%d.sqlite", i))
			testutil.FailErr(t, "create peer", os.WriteFile(peer, nil, 0o600))
			testutil.FailErr(t, "fill quota", os.Truncate(peer, (SessionBytes-16384)/4))
		}
		done, err := d.acquire(t.Context(), "other")
		testutil.FailErr(t, "acquire after recovery", err)
		defer done()
		err = d.publish(t.Context(), "other", 1, func() error {
			t.Fatal("published over quota after a failed size read")
			return nil
		})
		if !errors.Is(err, shell.ErrQuota) {
			t.Fatalf("publication after recovery = %v, want quota refusal", err)
		}
	})
}
