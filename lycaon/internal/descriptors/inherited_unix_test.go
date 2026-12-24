//go:build unix

package descriptors

import (
	"os"
	"os/exec"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestUnmarkedDescriptorsAreFoundWithAndWithoutAListing(t *testing.T) {
	kept, strays := openStrays(t)
	unlisted := func() (map[uintptr]struct{}, bool) { return nil, false }
	for name, list := range map[string]func() (map[uintptr]struct{}, bool){"listed": countNativeFDs, "unlisted": unlisted} {
		found := unmarked(list)
		for _, stray := range strays {
			if !slices.Contains(found, stray) {
				t.Errorf("%s: descriptor %d is missing from %v", name, stray, found)
			}
		}
		if slices.Contains(found, kept) || slices.ContainsFunc(found, func(fd int) bool { return fd <= 2 }) {
			t.Errorf("%s: %v holds a marked descriptor or a standard stream", name, found)
		}
	}
}

// Marking runs in a process of its own: it would also take from this one the
// descriptors by which the test runner finds what a test leaves behind.
func TestRetainedDescriptorsAreAllButTheOnesPassedOn(t *testing.T) {
	const mode = "PW_DESCRIPTORS_RETAIN_FIXTURE"
	if os.Getenv(mode) == "" {
		self, err := os.Executable()
		if err != nil {
			t.Fatalf("locate the test binary: %v", err)
		}
		cmd := exec.CommandContext(t.Context(), self, "-test.run=^TestRetainedDescriptorsAreAllButTheOnesPassedOn$")
		cmd.Env = append(os.Environ(), mode+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mark descriptors: %v: %s", err, out)
		}
		return
	}
	_, strays := openStrays(t)
	for _, passedOn := range [][]int{{strays[2], strays[0]}, {strays[1]}, nil} {
		for _, fd := range strays {
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
				t.Fatalf("clear close-on-exec on %d: %v", fd, err)
			}
		}
		RetainInherited(passedOn...)
		left := unmarked(countNativeFDs)
		slices.Sort(left)
		want := slices.Sorted(slices.Values(passedOn))
		if !slices.Equal(left, want) {
			t.Errorf("a started program would receive %v, want %v", left, want)
		}
	}
}

// openStrays returns a close-on-exec descriptor and copies of it without the
// mark, at low and high numbers.
func openStrays(t *testing.T) (int, []int) {
	t.Helper()
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open a close-on-exec descriptor: %v", err)
	}
	t.Cleanup(func() { _ = file.Close() })
	var strays []int
	for _, from := range []int{3, 50, 500} {
		stray, err := unix.FcntlInt(file.Fd(), unix.F_DUPFD, from)
		if err != nil {
			t.Fatalf("open a descriptor without close-on-exec: %v", err)
		}
		t.Cleanup(func() { _ = unix.Close(stray) })
		strays = append(strays, stray)
	}
	return int(file.Fd()), strays
}
