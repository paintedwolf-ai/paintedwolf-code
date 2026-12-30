package workerruntime

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRoundWithOnlyGitChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		ref  string
	}{
		{"unchanged", nil, ""},
		{"commit", []string{"commit", "--allow-empty", "-m", "record decision"}, "HEAD"},
		{"branch", []string{"branch", "review"}, "refs/heads/review"},
		{"tag", []string{"tag", "review"}, "refs/tags/review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEngineFixture(t)
			gittest.InitCommit(t, f.project, "source")
			task := f.claimMaterializedWorker()
			f.giveParentSession(task)
			root := task.WorkspaceRoot
			ref := tc.ref
			var oid string
			if ref != "" {
				gittest.Run(t, root, append([]string{"-c", "user.name=Worker", "-c", "user.email=worker@example.com"}, tc.args...)...)
				if ref == "HEAD" {
					ref = strings.TrimSpace(gittest.Run(t, root, "symbolic-ref", "HEAD"))
				}
				oid = strings.TrimSpace(gittest.Run(t, root, "rev-parse", ref))
			}
			won, err := f.engine.Queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete", Summary: "done"})
			if err != nil || !won {
				t.Fatalf("finish round: won=%t err=%v", won, err)
			}
			got, _ := f.engine.Tasks.Get(task.ID)
			if ref == "" {
				if got.MergeStatus == api.WorkerMergeStatusPending {
					t.Fatal("unchanged repository offered a merge")
				}
				return
			}
			_, manifest, ok, err := session.OpenTaskCheckpointStore(t.Context(), got, "")
			testutil.FailErr(t, "open checkpoint", err)
			if !ok || got.MergeStatus != api.WorkerMergeStatusPending || manifest.PrivateGit.Refs[ref] != oid {
				t.Fatalf("expected pending %s at %s, got status %q, checkpoint %+v", ref, oid, got.MergeStatus, manifest)
			}
		})
	}
}
