package workerworkspace

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBeforeWorkerWriteRecordsWorkerTouchAcrossSurfaces(t *testing.T) {
	for _, surface := range []string{toolcontract.SurfaceImplementInvestigate, toolcontract.SurfaceImplementDispatch} {
		t.Run(surface, func(t *testing.T) {
			mgr := New(nil, nil, nil)
			t.Cleanup(mgr.Close)
			mgr.SetTasks(&enrichmentJobs{task: &api.WorkerTask{ID: "job-1", Status: api.WorkerStatusRunning, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}})
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{WorkerJobID: "job-1", HandoffSessionID: "parent", HandoffAgentID: "job-1"},
				Turn:     tools.InvocationTurn{TurnSurfaceID: surface},
				Source: tools.InvocationSource{
					Roots:            []projectroot.RootRef{{ID: "root", Path: t.TempDir(), IsPrimary: true}},
					WorkerBranchRoot: t.TempDir(), BranchWorkspace: &boundBranch{},
				},
			}
			testutil.FailErr(t, "record worker write", mgr.BeforeWorkerWrite(t.Context(), tctx, projectpaths.WorkerWrite(t.Context(), tctx, "src/foo.go")))
			if got := mgr.Touches.Paths("job-1"); len(got) != 1 || got[0] != "src/foo.go" {
				t.Fatalf("worker touch paths = %v want [src/foo.go]", got)
			}
		})
	}
}

func TestBuildTrunkChangeFromRepoEventDigestsRegularFileWithinLimit(t *testing.T) {
	dir := t.TempDir()
	body := []byte("hello worker workspace\n")
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "hello.txt"), body, 0o600))

	ev := buildTrunkChangeFromRepoEvent("root-1", dir, "hello.txt", repochange.WorktreeChangeContent)
	sum := sha256.Sum256(body)
	wantHash := hex.EncodeToString(sum[:])
	if ev.NewSHA256 != wantHash || ev.NewSize != int64(len(body)) {
		t.Fatalf("trunk change = (sha256=%q size=%d), want (sha256=%q size=%d)", ev.NewSHA256, ev.NewSize, wantHash, len(body))
	}
}
