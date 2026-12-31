package adapter

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestTreeWriterNeverRemovesTheCopyItself(t *testing.T) {
	t.Parallel()
	for _, rel := range []string{"", ".", ".."} {
		root := filepath.Join(t.TempDir(), "copy")
		testutil.FailErr(t, "make copy", os.Mkdir(root, 0o755))
		kept := filepath.Join(root, "kept.txt")
		testutil.FailErr(t, "write file", os.WriteFile(kept, []byte("kept"), 0o600))
		w := NewTreeWriter(root)
		w.Begin(func(string) bool { return true })
		if err := w.Apply(rel, layeredfs.ParentEntry{Kind: layeredfs.EntryAbsent}, nil); err == nil {
			t.Errorf("Apply(%q) removed the copy without an error", rel)
		}
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("Apply(%q) lost a file of the copy: %v", rel, err)
		}
	}
}
