//go:build !windows

package privategit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// A worker can put anything under the names Git uses. Whichever way the host reads the repository, it
// takes ordinary files of a limited size and nothing else.
func TestAWorkersRepositoryIsReadFromOrdinaryFilesOnly(t *testing.T) {
	h := newHostileRepo(t)
	tree := h.run("rev-parse", "HEAD^{tree}")
	h.run("read-tree", tree)
	h.run("update-ref", "refs/heads/packed", h.head)
	h.run("pack-refs", "--all")
	h.run("update-ref", "refs/heads/loose", h.commit("loose", h.head))
	h.run("update-ref", "--create-reflog", "-m", "kept aside", "refs/stash", h.commit("stash", h.head))
	loose := h.run("rev-parse", "refs/heads/loose")
	view, err := getManagedView(h.mgr, h.viewID)
	testutil.FailErr(t, "find view", err)
	ctx := gitexec.AgentEntry(t.Context())

	answer := func(err error) string {
		if err != nil {
			return ""
		}
		return "read"
	}
	readers := map[string]func() string{
		"after a command": func() string {
			view.repos["."].startTips, view.repos["."].kept = nil, keptObjects{}
			return answer(retainNewPrivateObjects(ctx, h.mgr, view, "."))
		},
		"at a checkpoint": func() string {
			view.repos["."].kept = keptObjects{}
			_, err := h.mgr.CaptureCheckpointGitState(ctx, h.viewID, "checkpoint")
			return answer(err)
		},
		"at a restore": func() string {
			return answer(h.mgr.ReattachInstalledRepo(ctx, viewDirUnder(h.mgr.cfg.BackingDir, h.viewID), h.git, MaterializedRepoAt{InitialHead: h.head}))
		},
	}
	for file, limit := range map[string]int64{
		"HEAD":                                   gitrepo.MaxRefBytes,
		"packed-refs":                            maxGitMetadataBytes,
		"refs/heads/loose":                       gitrepo.MaxRefBytes,
		"index":                                  maxGitIndexBytes,
		"objects/" + loose[:2] + "/" + loose[2:]: 0,
	} {
		for name, read := range readers {
			t.Run(name+"/"+strings.ReplaceAll(file, "/", " "), func(t *testing.T) {
				gittest.RequireOrdinaryFile(t, filepath.Join(h.git, filepath.FromSlash(file)), limit, read)
			})
		}
	}
	gittest.RequireOrdinaryFile(t, filepath.Join(h.git, "logs", "refs", "stash"), maxGitMetadataBytes, readers["at a checkpoint"])
	gittest.RequireOrdinaryFile(t, filepath.Join(h.git, "objects", "info", "alternates"), 0, readers["at a restore"])
}

func TestTooManyEntriesAreNamedToTheCaller(t *testing.T) {
	h := newHostileRepo(t)
	h.write("refs/heads/"+strings.Repeat("a/", maxRefNameParts)+"b", h.head+"\n")
	err := h.operation(gitexec.AgentEntry(t.Context()))
	var tooMany *TooManyEntriesError
	if !errors.As(err, &tooMany) || tooMany.Kind != EntriesRefNameParts {
		t.Fatalf("a ref name of more than %d parts: %v", maxRefNameParts, err)
	}
	var kept *KeepError
	if !errors.As(err, &kept) || kept.Head != h.head || kept.Worktree == "" {
		t.Fatalf("the repository and the commit it is at are not named: %+v", kept)
	}

	folder, err := os.OpenRoot(filepath.Join(h.git, "objects"))
	testutil.FailErr(t, "open objects", err)
	defer func() { _ = folder.Close() }()
	few := &entryBudget{of: EntriesLooseObjects, limit: 1}
	if _, err := few.list(folder); !errors.As(err, &tooMany) || tooMany.Kind != EntriesLooseObjects || tooMany.Limit != 1 {
		t.Fatalf("a folder above its limit: %v", err)
	}
}
