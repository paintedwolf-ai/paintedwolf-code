package gitcmd

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// AdoptPlainWorkerView gives a worker's branch the managed view every write-leg worker has, over
// sources that hold no repository.
func AdoptPlainWorkerView(t *testing.T, worktree, workerID string) *privategit.Manager {
	t.Helper()
	mgr, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: filepath.Join(t.TempDir(), "pgit")})
	testutil.FailErr(t, "new private Git manager", err)
	viewID := "view-" + workerID
	testutil.FailErr(t, "adopt worker view", mgr.AdoptMaterializedView(t.Context(), privategit.MaterializedViewBinding{
		ViewID: viewID, WorkerID: workerID, RootID: "primary", TrunkDir: t.TempDir(), WorktreeDir: worktree,
	}))
	t.Cleanup(func() { _ = mgr.ReleaseView(viewID) })
	return mgr
}

func TestWorkerGitRetainsOnceAfterTheCommandEvenOnFailure(t *testing.T) {
	h := newHarness(t)
	fault := errors.New("retained store unavailable")
	calls := 0
	mgr, err := privategit.NewManager(privategit.ManagerConfig{
		BackingDir: t.TempDir(),
		FailObjectRetentionHook: func(string, string) error {
			calls++
			return fault
		},
	})
	testutil.FailErr(t, "manager", err)
	testutil.FailErr(t, "adopt", mgr.AdoptMaterializedView(t.Context(), privategit.MaterializedViewBinding{
		ViewID: "retention", WorkerID: "branch", TrunkDir: t.TempDir(), WorktreeDir: h.root,
		Installed: []privategit.MaterializedRepoAt{{RepoRel: "."}},
	}))
	t.Cleanup(func() { _ = mgr.ReleaseView("retention") })
	h.owners.PrivateGit = mgr
	h.tc.Identity.WorkerJobID = "later-round"
	h.tc.Source.WorkerBranchID = "branch"
	h.tc.Source.WorkerBranchRoot = h.root
	h.tc.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}

	notKept := func(got run, reject *toolrejection.ToolReject) bool {
		return reject.Code == policycode.GitObjectsNotKept && reject.Data["git_command_succeeded"] == true && got.result.EffectCertainty == toolcontract.EffectCompleted
	}
	for _, form := range []struct {
		args []string
		ends func(run, *toolrejection.ToolReject) bool
	}{
		{[]string{"status"}, func(got run, reject *toolrejection.ToolReject) bool {
			return reject.Data["reason"] == "git_view_sync_failed" && got.result.EffectCertainty == toolcontract.EffectUnknown
		}},
		{[]string{"add", "new.txt"}, notKept},
		{[]string{"commit", "-m", "worker", "--", "new.txt"}, notKept},
		{[]string{"restore", "--", "a.txt"}, notKept},
		{[]string{"checkout", "-b", "draft"}, notKept},
		// The command's own refusal stands first, and it changed nothing.
		{[]string{"checkout", "absent-branch"}, func(got run, reject *toolrejection.ToolReject) bool {
			return reject.Code == policycode.GitOperationPrecondition && reject.Data["reason"] != "git_view_sync_failed" && got.result.EffectCertainty == toolcontract.EffectNone
		}},
	} {
		calls = 0
		got := h.exec(append([]string{"git"}, form.args...)...)
		reject := toolrejection.AsToolReject(got.err)
		if calls != 1 || !errors.Is(got.err, fault) || got.result.Status == 0 || got.result.PublicationEligible || reject == nil || !form.ends(got, reject) {
			t.Errorf("%v: %d retention calls, result %+v, error %v", form.args, calls, got.result, got.err)
		}
	}
	if branch := strings.TrimSpace(h.git("branch", "--show-current")); branch != "draft" {
		t.Fatalf("checked out branch = %q", branch)
	}
	if body := h.git("show", "HEAD:new.txt"); body != "untracked\n" {
		t.Fatalf("committed file = %q", body)
	}
	if diff := h.git("diff", "--", "a.txt"); strings.TrimSpace(diff) != "" {
		t.Fatalf("restore did not survive: %q", diff)
	}
}
