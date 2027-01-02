//go:build linux

package linuxsandbox

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/pathrule"
)

// A rule cannot be decided for a file that the supervisor cannot name, so the
// call stops there instead of going on to the kernel unchecked.
func TestMetadataStopsWhereARuleCannotBeDecided(t *testing.T) {
	t.Parallel()
	held := newCreationFloors(Filesystem{WriteRoots: []string{"/"}, PathRules: []pathrule.Rule{{Below: "/", Pattern: "/p/closed"}}})
	free := newCreationFloors(Filesystem{WriteRoots: []string{"/"}})
	const unnamed = -1
	for _, call := range []pathCall{
		{Content: refusalRead},
		{Content: refusalCreate},
		{Content: refusalCreate, Path: "name-that-cannot-be-reached"},
	} {
		if got := held.metadata(unnamed, call); got.Errno == 0 {
			t.Errorf("%+v went on although a path rule applies: %+v", call, got)
		}
		if got := free.metadata(unnamed, call); got.Errno != 0 || got.Refusal != nil {
			t.Errorf("%+v was refused without a rule: %+v", call, got)
		}
	}
	if got := held.metadata(unnamed, pathCall{Content: refusalRead}); !errors.Is(unix.Errno(got.Errno), unix.EACCES) {
		t.Errorf("the refusal is %v", unix.Errno(got.Errno))
	}
}
