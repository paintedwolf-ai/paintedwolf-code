package workspace

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A writer interrupts the background reads of its database, waits until they
// have let go, and keeps new ones out until it is done.
func TestWritersInterruptBackgroundReads(t *testing.T) {
	d := NewDirectory(t.TempDir(), nil)
	var commits []Commit
	d.project = "s"
	d.OnCommit(func(c Commit) { commits = append(commits, c) })
	f := &Frame{area: &Area{directory: d}}
	app, other := Entry{Key: "a", Name: "app.db"}, Entry{Key: "b", Name: "app.db"}

	reading, release, err := f.Observe(t.Context(), app)
	testutil.FailErr(t, "observe", err)
	unrelated, releaseOther, err := f.Observe(t.Context(), other)
	testutil.FailErr(t, "observe another database", err)
	defer releaseOther()

	ctx, cancel := context.WithCancel(t.Context())
	context.AfterFunc(reading, cancel)
	if _, err := d.write(ctx, app.Key); !errors.Is(err, context.Canceled) {
		t.Fatalf("writer got the database while a read held it: %v", err)
	}
	if !errors.Is(context.Cause(reading), ErrBusy) || unrelated.Err() != nil {
		t.Fatalf("interrupted read: %v, unrelated read: %v", context.Cause(reading), unrelated.Err())
	}
	release()

	for _, attempt := range []bool{false, true} {
		done, err := d.write(t.Context(), app.Key)
		testutil.FailErr(t, "write", err)
		if _, _, err := f.Observe(t.Context(), app); !errors.Is(err, ErrBusy) {
			t.Fatalf("read beside a writer: %v", err)
		}
		if attempt {
			// A commit with an unknown outcome may have changed the database.
			failure := errors.New("outcome unknown")
			if err := d.publish(t.Context(), app.Key, 1, func() error { return failure }); !errors.Is(err, failure) {
				t.Fatalf("publish: %v", err)
			}
		}
		if len(commits) != 0 {
			t.Fatal("commit told while its writer still held the database")
		}
		done()
	}
	if len(commits) != 1 || commits[0] != (Commit{Project: "s", Database: app.Key}) {
		t.Fatalf("commits = %+v", commits)
	}
}
