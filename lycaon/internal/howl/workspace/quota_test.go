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
