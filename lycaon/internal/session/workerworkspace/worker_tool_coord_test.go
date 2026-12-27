package workerworkspace

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestWorkerTouchFollowsCommitAndKeepsItsRoot(t *testing.T) {
	for _, surface := range []string{toolcontract.SurfaceImplementInvestigate, "implement_dispatch"} {
		t.Run(surface, func(t *testing.T) {
			mgr := New(nil, nil, nil)
			t.Cleanup(mgr.Close)
			tc := tools.ToolContext{
				Identity: tools.InvocationIdentity{WorkerJobID: "job"},
				Turn:     tools.InvocationTurn{TurnSurfaceID: surface},
				Source: tools.InvocationSource{ActiveRootID: "one", Roots: []projectroot.RootRef{
					{ID: "one", IsPrimary: true}, {ID: "two", Label: "other"},
				}},
			}
			path := layeredfs.QualifiedPath{RootID: "two", Rel: "src/foo.go"}
			testutil.FailErr(t, "reserve worker write", mgr.BeforeWorkerWrite(t.Context(), tc, path.Rel))
			if len(mgr.Touches.Paths("job")) != 0 || resolveObservationLayer(mgr, nil, "job", path, "") != layeredfs.LayerTrunk {
				t.Fatal("reservation marked the file private")
			}
			mgr.AfterWorkerWrite(t.Context(), tc, tools.WorkerFileObservationFacts{RootID: path.RootID, RelPath: path.Rel})
			if got := mgr.Touches.Paths("job"); len(got) != 1 || got[0] != "@other/src/foo.go" || resolveObservationLayer(mgr, nil, "job", path, "") != layeredfs.LayerPrivate {
				t.Fatalf("committed file missing from private layer or paths %v", got)
			}
			path.RootID = "one"
			if resolveObservationLayer(mgr, nil, "job", path, "") != layeredfs.LayerTrunk {
				t.Fatal("a different root inherited this write")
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
