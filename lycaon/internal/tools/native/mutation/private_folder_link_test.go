package mutation

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A project link gives no way to change what a command may not change under its
// own name. A file in an ordinary folder can be removed through its link.
func TestALinkDoesNotOpenAPrivateFolderForChanges(t *testing.T) {
	for folder, private := range map[string]bool{".paintedwolf/recovery": true, ".git": true, "ordinary": false} {
		for name, argv := range map[string][]string{
			"create": {"touch", "kept/new"}, "remove": {"rm", "kept/file"}, "replace": {"cp", "other", "kept/file"},
			"move in": {"mv", "other", "kept/new"}, "make a folder": {"mkdir", "kept/new"},
		} {
			t.Run(folder+"/"+name, func(t *testing.T) {
				h := newHarness(t, map[string]string{folder + "/file": "before", "other": "after"})
				testutil.FailErr(t, "link the folder", os.Symlink(filepath.FromSlash(folder), h.path("kept")))
				result := h.run("", argv...)
				content, err := os.ReadFile(h.path(folder + "/file"))
				unchanged := err == nil && string(content) == "before" && h.absent(folder+"/new")
				if want := private || name != "remove"; unchanged != want {
					t.Errorf("%q: unchanged = %t, want %t: %+v, error %v", argv, unchanged, want, result.result, result.err)
				}
			})
		}
	}
}
