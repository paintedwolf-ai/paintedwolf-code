//go:build linux || darwin

package shell

import (
	"bytes"
	"errors"
	"os"
	"os/signal"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Constrain only a disposable child. The pending row and receipt fit in
// cache, then the OS refuses file growth at SQLite COMMIT. No shared
// filesystem needs to run out of space for the test.
func TestFileFullDuringCommit(t *testing.T) {
	const fullConfirmed = 83
	if childPhase() == "full" {
		h := openChildHost(t)
		var out bytes.Buffer
		in := publicationInvocation(h)
		in.Stdout = &out
		in.Args = append(in.Args, "BEGIN; CREATE TABLE added(name TEXT); INSERT INTO tasks(note,padding) VALUES('lost',zeroblob(524288)) RETURNING id; COMMIT")
		attempted := false
		in.Broker = publicationProbe{h, func(path string, size int64, commit func() error) error {
			current, e := os.Stat(path)
			if e != nil || current.Size() >= size {
				t.Fatalf("expected growth %v %v", current, e)
			}
			var old unix.Rlimit
			if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &old); err != nil {
				testutil.FailErr(t, "getrlimit", err)
			}
			limit := old
			limit.Cur = uint64(current.Size())
			signal.Ignore(syscall.SIGXFSZ)
			defer signal.Reset(syscall.SIGXFSZ)
			if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &limit); err != nil {
				testutil.FailErr(t, "setrlimit", err)
			}
			defer func() {
				if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &old); err != nil {
					testutil.FailErr(t, "setrlimit", err)
				}
			}()
			attempted = true
			return commit()
		}}
		r, err := Run(t.Context(), in)
		var failure *sqlite.Error
		if !attempted || !errors.As(err, &failure) || r.Status != 1 || len(r.Commits) != 0 || out.Len() != 0 || h.bytes != 0 || h.holds != 0 {
			t.Fatalf("failed commit %+v %v %v %q", r, err, failure, out.String())
		}
		switch failure.Code() & 255 {
		case lib.SQLITE_FULL, lib.SQLITE_IOERR:
		default:
			t.Fatal(failure)
		}
		t.Logf("SQLite commit failure code=%d commits=%d reported bytes=%d", failure.Code(), len(r.Commits), out.Len())
		os.Exit(fullConfirmed)
	}
	h := seedPublication(t)
	t.Log(publicationChild(t, h, "full", fullConfirmed))
	verifyPublication(t, h, "1|kept|\n", true)
	receipts, err := Receipt(t.Context(), publicationInvocation(h))
	if err != nil || len(receipts) != 0 {
		t.Fatal(receipts, err)
	}
	retry := invoke(t, h, "pending", 0, "2\n", mainPath, "INSERT INTO tasks(note) VALUES('retry') RETURNING id")
	if len(retry.Commits) != 1 || retry.Commits[0].Generation != 2 {
		t.Fatal(retry)
	}
}
