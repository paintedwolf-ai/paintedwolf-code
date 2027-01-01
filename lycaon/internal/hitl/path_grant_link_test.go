package hitl

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Saving the approval of one link must not replace that of another link to the
// same file.
func TestApprovalsOfTwoLinksToOneFileAreKeptApart(t *testing.T) {
	dir := fspath.CanonicalPath(t.TempDir())
	file := pathgrant.Path{Path: filepath.Join(dir, "file"), Access: pathgrant.AccessRead}
	testutil.FailErr(t, "write file", os.WriteFile(file.Path, []byte("x"), 0o600))
	id := func(named string) string {
		return pathGrantID(ProposedAction{}, file, named, ApprovalGrantScopeChat, ApprovalRungChat)
	}
	ids := map[string]string{id(""): "file"}
	for _, name := range []string{"one", "two"} {
		link := filepath.Join(dir, name)
		testutil.FailErr(t, "write link", os.Symlink(file.Path, link))
		if other, taken := ids[id(link)]; taken {
			t.Errorf("%s shares its approval with %s", name, other)
		}
		ids[id(link)] = name
	}
	if id(file.Path) != id("") {
		t.Error("naming the file itself changes its approval")
	}
}
