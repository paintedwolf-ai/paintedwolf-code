package repochangetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
)

func deliver(t *testing.T, root string, incarnation uint64, changes ...repochange.WorktreeChange) {
	t.Helper()
	var opening repochange.OpeningProvenance
	if incarnation != 0 {
		opening = repochange.OpeningProvenance{Incarnation: incarnation, Epoch: repochange.CurrentEpoch(root)}
	}
	repochange.Notify(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged,
		Source: repochange.SourceWatcher, Changes: changes, Opening: opening})
}

func content(path string) repochange.WorktreeChange {
	return repochange.WorktreeChange{Path: path, Kind: repochange.WorktreeChangeContent}
}

func resync() repochange.WorktreeChange {
	return repochange.WorktreeChange{Path: ".", Kind: repochange.WorktreeChangeResync}
}

func wantMissing(t *testing.T, f *Fixture, want ...string) {
	t.Helper()
	got, _ := f.missing()
	if !slices.Equal(got, want) {
		t.Fatalf("missing = %v, want %v", got, want)
	}
}

func TestFixtureAwaitsEveryWrittenPathAfterBegin(t *testing.T) {
	root := t.TempDir()
	d := RecordDeliveries(t, root)
	deliver(t, root, 0, content("a/one.go"))
	f := d.Begin()
	f.Write(t, "a/one.go", []byte("package a\n"))
	f.Write(t, "a/b/two.go", []byte("package b\n"))
	wantMissing(t, f, "a", "a/b", "a/b/two.go", "a/one.go")
	deliver(t, root, 0, content("a/one.go"), content("a/b"))
	wantMissing(t, f, "a", "a/b/two.go")
	deliver(t, root, 0, content("a"), content("a/b/two.go"))
	wantMissing(t, f)
	f.Await(t)
}

func TestFixtureAwaitsBothNamesOfARenameAndARemovedPath(t *testing.T) {
	root := t.TempDir()
	d := RecordDeliveries(t, root)
	f := d.Begin()
	f.Write(t, "old.go", []byte("package old\n"))
	f.Write(t, "gone.go", []byte("package gone\n"))
	f.Rename(t, "old.go", "moved/new.go")
	f.Remove(t, "gone.go")
	deliver(t, root, 0, content("old.go"), content("gone.go"), content("moved"))
	wantMissing(t, f, "moved/new.go")
	deliver(t, root, 0, content("moved/new.go"))
	wantMissing(t, f)
	f.Await(t)
}

func TestFixtureAwaitsDirectoriesSymlinksAndModeChanges(t *testing.T) {
	root := t.TempDir()
	d := RecordDeliveries(t, root)
	f := d.Begin()
	f.Write(t, "dir/one.go", []byte("package dir\n"))
	f.Symlink(t, "one.go", "dir/link.go")
	f.Symlink(t, "../dir", "links/dir")
	f.Chmod(t, "dir", 0o700)
	f.Mkdir(t, "empty/nested")
	deliver(t, root, 0, content("dir"), content("dir/one.go"), content("dir/link.go"), content("links"), content("empty"))
	wantMissing(t, f, "empty/nested", "links/dir")
	deliver(t, root, 0, content("links/dir"), content("empty/nested"))
	wantMissing(t, f)
	f.Await(t)
}

func TestFixtureResyncAfterBeginReplacesDroppedPaths(t *testing.T) {
	root := t.TempDir()
	d := RecordDeliveries(t, root)
	f := d.Begin()
	f.Write(t, "one.go", []byte("package one\n"))
	deliver(t, root, 1, resync())
	wantMissing(t, f, "one.go")
	deliver(t, root, 0, resync())
	wantMissing(t, f)
	f.Await(t)
}

type deadlineTB struct {
	testing.TB
	ctx      context.Context
	deadline time.Time
	fatal    string
	fatalErr error
}

func (d *deadlineTB) Helper()                           {}
func (d *deadlineTB) Context() context.Context          { return d.ctx }
func (d *deadlineTB) Deadline() (time.Time, bool)       { return d.deadline, !d.deadline.IsZero() }
func (d *deadlineTB) Fatalf(format string, args ...any) { d.fatal = fmt.Sprintf(format, args...) }
func (d *deadlineTB) Fatal(args ...any) {
	if len(args) == 1 {
		if err, ok := args[0].(error); ok {
			d.fatalErr = err
		}
	}
	d.fatal = fmt.Sprint(args...)
}

func requireFixtureAwaitError(t *testing.T, err, wantCause error, wantRoot string, wantMissing []string) {
	t.Helper()
	if !errors.Is(err, wantCause) {
		t.Fatalf("await error = %v, want cause %v", err, wantCause)
	}
	var awaitErr *fixtureAwaitError
	if !errors.As(err, &awaitErr) {
		t.Fatalf("await error = %T (%v), want *fixtureAwaitError", err, err)
	}
	if awaitErr.root != wantRoot || !slices.Equal(awaitErr.missing, wantMissing) {
		t.Fatalf("await error = (root=%q missing=%v), want (root=%q missing=%v)", awaitErr.root, awaitErr.missing, wantRoot, wantMissing)
	}
}

func TestFixtureAwaitReportsMissingPathsAtTheTestDeadline(t *testing.T) {
	root := t.TempDir()
	d := RecordDeliveries(t, root)
	f := d.Begin()
	f.Write(t, "late/one.go", []byte("package late\n"))
	deliver(t, root, 0, content("late"))
	tb := &deadlineTB{TB: t, ctx: t.Context(), deadline: time.Unix(0, 0)}
	f.Await(tb)
	requireFixtureAwaitError(t, tb.fatalErr, errFixtureAwaitDeadline, d.root, []string{"late/one.go"})
}

func TestFixtureAwaitFailsOnceASettledWatchMissedAPath(t *testing.T) {
	root := t.TempDir()
	d := RecordDeliveries(t, root)
	Watch(t, root)
	written := d.Begin()
	written.Write(t, "one.go", []byte("package one\n"))
	written.Await(t)
	// The fixture expects a write the test never makes.
	f := d.Begin()
	f.want = append(f.want, "never.go")
	tb := &deadlineTB{TB: t, ctx: t.Context()}
	wantCause := errFixtureSettledWithoutDelivery
	switch status := settle(t.Context(), tb, d.root); status {
	case repochange.SettleQuiet:
	case repochange.SettleUnproven:
		// Without a delivery proof only the test deadline ends the wait.
		tb.deadline = time.Unix(0, 0)
		wantCause = errFixtureAwaitDeadline
	default:
		t.Fatalf("settle %q: %v", root, status)
	}
	f.Await(tb)
	requireFixtureAwaitError(t, tb.fatalErr, wantCause, d.root, []string{"never.go"})
}

func TestFixtureAwaitRejectsInterruptedStream(t *testing.T) {
	root := t.TempDir()
	d := RecordDeliveries(t, root)
	f := d.Begin()
	f.want = append(f.want, "never.go")
	// Use an unbounded live context to prove interruption fails immediately
	// without waiting for a deadline.
	tb := &deadlineTB{TB: t, ctx: t.Context()}
	err := f.awaitErr(tb, func(context.Context, testing.TB, string) repochange.SettleStatus {
		return repochange.SettleInterrupted
	})
	requireFixtureAwaitError(t, err, errFixtureStreamInterrupted, d.root, []string{"never.go"})
}

func TestFixtureAwaitsEveryObserverOfTheDelivery(t *testing.T) {
	root := t.TempDir()
	d := RecordDeliveries(t, root)
	entered, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == d.root && ev.Kind == repochange.WorktreeChanged {
			close(entered)
			<-release
		}
	}))
	f := d.Begin()
	f.Write(t, "one.go", []byte("package one\n"))
	published := make(chan struct{})
	go func() {
		defer close(published)
		repochange.Notify(context.Background(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged,
			Source: repochange.SourceWatcher, Changes: []repochange.WorktreeChange{content("one.go")}})
	}()
	<-entered
	if f.publishing() == nil {
		t.Fatal("delivery still reaching an observer reported as published")
	}
	close(release)
	<-published
	f.Await(t)
	if f.publishing() != nil {
		t.Fatal("finished delivery still reported as publishing")
	}
}
