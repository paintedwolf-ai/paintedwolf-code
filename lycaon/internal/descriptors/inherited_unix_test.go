//go:build unix

package descriptors

import (
	"os"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestInheritedDescriptorsAreFoundWithAndWithoutAListing(t *testing.T) {
	kept, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open a close-on-exec descriptor: %v", err)
	}
	defer func() { _ = kept.Close() }()
	var strays []int
	for _, from := range []int{3, 500} {
		stray, err := unix.FcntlInt(kept.Fd(), unix.F_DUPFD, from)
		if err != nil {
			t.Fatalf("open a descriptor without close-on-exec: %v", err)
		}
		t.Cleanup(func() { _ = unix.Close(stray) })
		strays = append(strays, stray)
	}
	unlisted := func() (map[uintptr]struct{}, bool) { return nil, false }
	for name, list := range map[string]func() (map[uintptr]struct{}, bool){"listed": countNativeFDs, "unlisted": unlisted} {
		found := inherited(list)
		for _, stray := range strays {
			if !slices.Contains(found, stray) {
				t.Errorf("%s: descriptor %d is missing from %v", name, stray, found)
			}
		}
		if slices.Contains(found, int(kept.Fd())) || slices.ContainsFunc(found, func(fd int) bool { return fd <= 2 }) {
			t.Errorf("%s: %v holds a descriptor that is not inherited by accident", name, found)
		}
	}
	RetainInherited()
	if left := inherited(countNativeFDs); len(left) != 0 {
		t.Errorf("a started program would still receive %v", left)
	}
}
