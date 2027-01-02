//go:build darwin

package fseffect

import (
	"errors"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A modification time earlier than a root folder's birth time by less than a
// second still moves birth on macOS and must be refused so the root identity
// stays unchanged.
func TestRootModifyTimeWithinBirthSecondIsRefused(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	beforeID, err := fspath.EntryIdentity(root)
	testutil.FailErr(t, "read root identity", err)
	var st unix.Stat_t
	testutil.FailErr(t, "stat root", unix.Stat(root, &st))
	birth := time.Unix(st.Btim.Unix())
	if birth.Nanosecond() == 0 {
		t.Skip("filesystem birth time has whole-second precision")
	}
	earlierSameSecond := birth.Add(-time.Nanosecond)
	if earlierSameSecond.Unix() != birth.Unix() {
		t.Fatalf("expected same second: birth=%v earlier=%v", birth, earlierSameSecond)
	}
	_, err = ChangeTimes(TimesRequest{
		Location: Location{Root: root, Rel: "."},
		Modify:   &earlierSameSecond,
	})
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Times(birth-1ns) = %v, want permission error", err)
	}
	afterID, err := fspath.EntryIdentity(root)
	testutil.FailErr(t, "read root identity after", err)
	if afterID != beforeID {
		t.Fatalf("root identity changed from %q to %q", beforeID, afterID)
	}
}
