//go:build unix

package native

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// A rename needs no access to what a folder holds.
func TestMoveTakesAFolderWithAnUnreadablePart(t *testing.T) {
	root := t.TempDir()
	closed := filepath.Join(root, "plain", "closed")
	testutil.FailErr(t, "make the folder", os.MkdirAll(closed, 0o755))
	testutil.FailErr(t, "close it", os.Chmod(closed, 0))
	t.Cleanup(func() {
		_ = os.Chmod(closed, 0o755)
		_ = os.Chmod(filepath.Join(root, "moved", "closed"), 0o755)
	})
	_, err := (&MoveTool{Boundary: nativefixture.Boundary(t)}).Move(t.Context(), MoveInput{Pairs: []FilePair{{From: "plain", To: "moved"}}, Directories: true}, nativefixture.Context(root))
	testutil.FailErr(t, "move", err)
}
