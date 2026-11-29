//go:build darwin || linux

package search

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestFindAccessTimeOfLinkOperand(t *testing.T) {
	h := newHarness(t, map[string]string{"input": ""})
	link := filepath.Join(h.root, "link")
	symlink(t, "input", link)
	stamp := unix.NsecToTimeval(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	testutil.FailErr(t, "set link time", unix.Lutimes(link, []unix.Timeval{stamp, stamp}))

	h.exec("", "find", "link", "!", "-newerat", "2000-01-02", "-printf", "%p\\n").expect(t, "link access time", "link\n", "", 0)
}
