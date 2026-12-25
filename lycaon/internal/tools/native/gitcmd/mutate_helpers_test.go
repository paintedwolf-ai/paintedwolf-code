package gitcmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestALinkOutOfTheRepositoryIsAPreconditionThatNamesIt(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	gittest.Init(t, dir)
	refs := filepath.Join(dir, ".git", "refs")
	testutil.FailErr(t, "remove references", os.RemoveAll(refs))
	testutil.FailErr(t, "link references", os.Symlink(outside, refs))
	_, err := git.NewManager().ListStashes(t.Context(), dir, 0, 1)
	result, err := settleGitError(err, io.Discard, toolcontract.EffectNone)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.GitOperationPrecondition || reject.Data["path"] != ".git/refs" || result.EffectCertainty != toolcontract.EffectNone {
		t.Fatalf("result = %+v, error = %v", result, err)
	}
}
