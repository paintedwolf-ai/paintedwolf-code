package mutation

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// Nobody is told of a link where an ordinary file stands in the way.
func TestMutationThroughAFileNamesNoLink(t *testing.T) {
	for _, words := range [][]string{
		{"mkdir", "-p", "file"},
		{"mkdir", "-p", "file/child"},
		{"touch", "file/child"},
		{"cp", "source", "file/child"},
		{"mv", "source", "file/child"},
		{"rm", "file/child"},
	} {
		t.Run(strings.Join(words, " "), func(t *testing.T) {
			h := newHarness(t, map[string]string{"file": "keep", "source": "data"})
			r := h.run("", words...)
			t.Logf("status %d, stderr %q, err %v", r.result.Status, r.stderr, r.err)
			if r.err == nil && r.result.Status == 0 {
				t.Error("the command passed")
			}
			if errors.Is(r.err, fseffect.ErrSymlink) {
				t.Errorf("error = %v, want none about a link", r.err)
			}
			if h.read("file") != "keep" || h.read("source") != "data" {
				t.Error("a file changed")
			}
		})
	}
}
