package projectsource

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestObserveAgentEffectRejectsHalfFinishedLinkRename(t *testing.T) {
	root := t.TempDir()
	const linkTarget = "dest-target"
	sum := sha256.Sum256([]byte(linkTarget))
	sha := hex.EncodeToString(sum[:])

	testutil.FailErr(t, "create source symlink", os.Symlink(linkTarget, filepath.Join(root, "old-link")))
	testutil.FailErr(t, "create target symlink", os.Symlink(linkTarget, filepath.Join(root, "new-link")))

	plan := &sourceeffect.Plan{
		Record: sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{
				RootID:     "root-1",
				Path:       "new-link",
				FromRootID: "root-1",
				FromPath:   "old-link",
				EntryKind:  sourceledger.EntryKindLink,
			},
			Op:           api.SourceChangeOpRename,
			BeforeSHA256: sha,
			AfterSHA256:  sha,
		},
		Target: fseffect.Location{Root: root, Rel: "new-link"},
		From:   fseffect.Location{Root: root, Rel: "old-link"},
	}

	if err := observeAgentEffect(plan); err == nil {
		t.Fatal("observeAgentEffect counted half-finished link rename as committed while source link still exists")
	}

	testutil.FailErr(t, "remove source symlink", os.Remove(filepath.Join(root, "old-link")))
	if err := observeAgentEffect(plan); err != nil {
		t.Fatalf("observeAgentEffect after source symlink removed = %v, want nil", err)
	}
}
