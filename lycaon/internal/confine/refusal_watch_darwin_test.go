package confine

import (
	"os"
	"slices"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every stream of an earlier engine is ended by its record. One that is still there
// afterwards stays on record beside the streams that follow, for the next engine.
func TestAStreamStaysOnRecordUntilItEnds(t *testing.T) {
	self, known := osprocess.IncarnationOf(os.Getpid())
	parent, parentKnown := osprocess.IncarnationOf(os.Getppid())
	if !known || !parentKnown {
		t.Fatal("this process has no identity")
	}
	var asked []osprocess.Incarnation
	refuse := true
	source := logStreamSource{stateRoot: t.TempDir(), custody: ProcessCustody{End: func(inc osprocess.Incarnation) error {
		asked = append(asked, inc)
		if refuse && inc == parent {
			return syscall.EPERM
		}
		return nil
	}}}
	source.record(parent.PID)
	for _, step := range []struct {
		refuse bool
		want   []osprocess.Incarnation
	}{{true, []osprocess.Incarnation{parent}}, {false, []osprocess.Incarnation{parent}}, {false, nil}} {
		refuse, asked = step.refuse, nil
		source.reclaim()
		if !slices.Equal(asked, step.want) {
			t.Errorf("the next engine ended %v, want %v", asked, step.want)
		}
		source.record(self.PID)
		source.forget(self.PID)
	}
	if _, err := os.Stat(source.path()); !os.IsNotExist(err) {
		testutil.FailErr(t, "look for the record", err)
		t.Error("a record without streams stays")
	}
}
