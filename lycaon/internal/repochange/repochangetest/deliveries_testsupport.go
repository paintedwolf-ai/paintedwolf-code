package repochangetest

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Deliveries records the paths the watcher delivered for one root. A platform
// barrier cannot always prove that earlier writes were delivered, but every
// write made after a stream opens is delivered eventually, or replaced by a
// resync when the platform drops events.
type Deliveries struct {
	root    string
	mu      sync.Mutex
	changed chan struct{}
	seq     uint64
	last    map[string]uint64
	resync  uint64
}

// RecordDeliveries records watcher deliveries for root until test cleanup.
func RecordDeliveries(t testing.TB, root string) *Deliveries {
	t.Helper()
	d := &Deliveries{root: filepath.Clean(root), changed: make(chan struct{}), last: map[string]uint64{}}
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if filepath.Clean(ev.ProjectDir) != d.root || !slices.Contains(ev.Sources(), repochange.SourceWatcher) || ev.Kind != repochange.WorktreeChanged {
			return
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		_, opening := ev.PureOpening()
		d.seq++
		for _, change := range ev.Changes {
			if change.Source != repochange.SourceWatcher {
				continue
			}
			// A watch opening reports its own coverage; only a later resync
			// stands in for events the platform dropped.
			if change.Kind == repochange.WorktreeChangeResync && !opening {
				d.resync = d.seq
			}
			d.last[change.Path] = d.seq
		}
		close(d.changed)
		d.changed = make(chan struct{})
	}))
	return d
}

// Fixture is a set of changes made while the root is watched.
type Fixture struct {
	d     *Deliveries
	begin uint64
	epoch repochange.Epoch
	want  []string
}

// Begin starts a fixture. Call it once the watch has opened and settled.
func (d *Deliveries) Begin() *Fixture {
	d.mu.Lock()
	defer d.mu.Unlock()
	return &Fixture{d: d, begin: d.seq, epoch: repochange.CurrentEpoch(d.root)}
}

// Write creates rel with body. The file and every directory it creates must
// be delivered before Await returns.
func (f *Fixture) Write(t testing.TB, rel string, body []byte) {
	t.Helper()
	rel = filepath.ToSlash(filepath.Clean(rel))
	f.expectNewParents(rel)
	abs := filepath.Join(f.d.root, rel)
	testutil.FailErr(t, "create fixture parent", os.MkdirAll(filepath.Dir(abs), 0o750))
	testutil.FailErr(t, "write fixture file", os.WriteFile(abs, body, 0o600))
	f.want = append(f.want, rel)
}

// Rename moves from to to. Both names must be delivered before Await
// returns, along with every directory the move creates.
func (f *Fixture) Rename(t testing.TB, from, to string) {
	t.Helper()
	from, to = filepath.ToSlash(filepath.Clean(from)), filepath.ToSlash(filepath.Clean(to))
	f.expectNewParents(to)
	abs := filepath.Join(f.d.root, to)
	testutil.FailErr(t, "create fixture parent", os.MkdirAll(filepath.Dir(abs), 0o750))
	testutil.FailErr(t, "rename fixture file", os.Rename(filepath.Join(f.d.root, from), abs))
	f.want = append(f.want, from, to)
}

// Mkdir creates the directory rel. It and every directory it creates must be
// delivered before Await returns.
func (f *Fixture) Mkdir(t testing.TB, rel string) {
	t.Helper()
	rel = filepath.ToSlash(filepath.Clean(rel))
	f.expectNewParents(rel)
	abs := filepath.Join(f.d.root, rel)
	testutil.FailErr(t, "create fixture parent", os.MkdirAll(filepath.Dir(abs), 0o750))
	testutil.FailErr(t, "create fixture directory", os.Mkdir(abs, 0o750))
	f.want = append(f.want, rel)
}

// Remove deletes the file rel, which must be delivered before Await returns.
func (f *Fixture) Remove(t testing.TB, rel string) {
	t.Helper()
	rel = filepath.ToSlash(filepath.Clean(rel))
	testutil.FailErr(t, "remove fixture file", os.Remove(filepath.Join(f.d.root, rel)))
	f.want = append(f.want, rel)
}

// Symlink creates rel pointing at target. The link and every directory it
// creates must be delivered before Await returns.
func (f *Fixture) Symlink(t testing.TB, target, rel string) {
	t.Helper()
	rel = filepath.ToSlash(filepath.Clean(rel))
	f.expectNewParents(rel)
	abs := filepath.Join(f.d.root, rel)
	testutil.FailErr(t, "create fixture parent", os.MkdirAll(filepath.Dir(abs), 0o750))
	testutil.FailErr(t, "link fixture path", os.Symlink(target, abs))
	f.want = append(f.want, rel)
}

// Chmod changes the mode of rel, which must be delivered before Await returns.
func (f *Fixture) Chmod(t testing.TB, rel string, mode os.FileMode) {
	t.Helper()
	rel = filepath.ToSlash(filepath.Clean(rel))
	testutil.FailErr(t, "chmod fixture path", os.Chmod(filepath.Join(f.d.root, rel), mode))
	f.want = append(f.want, rel)
}

func (f *Fixture) expectNewParents(rel string) {
	for dir := filepath.ToSlash(filepath.Dir(rel)); dir != "."; dir = filepath.ToSlash(filepath.Dir(dir)) {
		if _, err := os.Lstat(filepath.Join(f.d.root, dir)); os.IsNotExist(err) {
			f.want = append(f.want, dir)
		}
	}
}

// Await blocks until the watcher delivered every fixture path after Begin, or
// a resync after Begin replaced them, and every observer has received those
// deliveries. A quiet settle proves the watcher handled every change, so a
// path still missing after one fails at once. When the platform cannot prove
// delivery, only testutil.WaitDeadline bounds the wait; without a test
// deadline it is unbounded.
var (
	errFixtureSettledWithoutDelivery = errors.New("watcher settled without delivering fixture writes")
	errFixtureUnwatched              = errors.New("fixture writes were made without a watch")
	errFixtureStreamInterrupted      = errors.New("watcher stream interrupted before delivering fixture writes")
	errFixtureAwaitDeadline          = errors.New("watcher did not deliver fixture writes before the test ended")
)

type fixtureAwaitError struct {
	cause   error
	root    string
	missing []string
}

func (e *fixtureAwaitError) Error() string {
	return fmt.Sprintf("%s under %s: %v", e.cause, e.root, e.missing)
}

func (e *fixtureAwaitError) Unwrap() error { return e.cause }

func (f *Fixture) Await(t testing.TB) {
	t.Helper()
	if err := f.awaitErr(t, settle); err != nil {
		t.Fatal(err)
	}
}

func (f *Fixture) awaitErr(t testing.TB, settleFn func(context.Context, testing.TB, string) repochange.SettleStatus) error {
	t.Helper()
	ctx := t.Context()
	if deadline, ok := testutil.WaitDeadline(t); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	for {
		missing, _ := f.missing()
		var changed <-chan struct{}
		if len(missing) == 0 {
			// Observers run in turn on the publisher's path, so this one can
			// see a delivery before the rest of them do.
			if changed = f.publishing(); changed == nil {
				return nil
			}
		} else {
			status := settleFn(ctx, t, f.d.root)
			if missing, changed = f.missing(); len(missing) == 0 {
				continue
			}
			switch status {
			case repochange.SettleQuiet:
				return &fixtureAwaitError{cause: errFixtureSettledWithoutDelivery, root: f.d.root, missing: missing}
			case repochange.SettleUnwatched:
				return &fixtureAwaitError{cause: errFixtureUnwatched, root: f.d.root, missing: missing}
			case repochange.SettleUnsettled:
				// A watch closed during the settle reports as unwatched on
				// the next one; a passed deadline is reported below.
				if ctx.Err() == nil {
					continue
				}
			case repochange.SettleUnproven:
			}
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return &fixtureAwaitError{cause: errFixtureAwaitDeadline, root: f.d.root, missing: missing}
		}
	}
}

// SettleWatch settles root's watch and fails t if the root is unwatched or
// unsettled on a barrier-ordered platform.
func SettleWatch(t testing.TB, root string) {
	t.Helper()
	status := settle(t.Context(), t, root)
	if status == repochange.SettleUnwatched {
		t.Fatalf("settle %q: root is unwatched", root)
	}
	if status == repochange.SettleUnsettled {
		t.Fatalf("settle %q: watch did not settle before deadline", root)
	}
}

// settle settles root's watch within testutil.WaitDeadline, or without bound
// when the test has no deadline.
func settle(ctx context.Context, t testing.TB, root string) repochange.SettleStatus {
	wait := time.Duration(math.MaxInt64)
	if deadline, ok := testutil.WaitDeadline(t); ok {
		wait = time.Until(deadline)
	}
	return repochange.SettleRootStatus(ctx, root, wait)
}

// missing returns the sorted fixture paths not yet delivered after Begin and a
// channel closed by the next delivery.
func (f *Fixture) missing() ([]string, <-chan struct{}) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	var missing []string
	if f.d.resync <= f.begin {
		for _, path := range f.want {
			if f.d.last[path] <= f.begin {
				missing = append(missing, path)
			}
		}
	}
	slices.Sort(missing)
	return missing, f.d.changed
}

// publishing returns the completion of a publication begun after Begin that
// is still reaching observers, or nil when none remains.
func (f *Fixture) publishing() <-chan struct{} {
	return repochange.Delivery(f.d.root, f.d.root)
}
