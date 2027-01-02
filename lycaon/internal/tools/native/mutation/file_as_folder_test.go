package mutation

import (
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// A file that stands where a folder is needed is an ordinary failure of the
// command, told by the operand and not by the resolved address.
func TestAFileInPlaceOfAFolderFailsByItsOperand(t *testing.T) {
	for _, words := range [][]string{
		{"mkdir", "-p", "file/child"},
		{"touch", "file/child"},
		{"chmod", "600", "file/child"},
		{"cp", "source", "file/child"},
		{"cp", "file/child", "copy"},
		{"mv", "source", "file/child"},
		{"mv", "file/child", "moved"},
		{"rm", "file/child"},
		{"rmdir", "file/child"},
	} {
		t.Run(strings.Join(words, " "), func(t *testing.T) {
			h := newHarness(t, map[string]string{"file": "keep", "source": "data"})
			r := h.run("", words...)
			if r.err != nil || r.result.Status != 1 {
				t.Errorf("status %d, error %v, want an ordinary failure", r.result.Status, r.err)
			}
			if !strings.Contains(r.stderr, "file/child: "+projectpaths.UtilityMessage(syscall.ENOTDIR)) || strings.Contains(r.stderr, h.path("")) {
				t.Errorf("stderr = %q, want the operand and what is wrong with it", r.stderr)
			}
			if h.read("file") != "keep" || h.read("source") != "data" {
				t.Error("a file changed")
			}
		})
	}
}
