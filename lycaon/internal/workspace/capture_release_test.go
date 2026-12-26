//go:build darwin || linux

package workspace

import (
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCaptureKeepsWorkerFilesWhileRepliesCommit(t *testing.T) {
	for _, location := range []string{"local", "placed"} {
		t.Run(location, func(t *testing.T) {
			project := t.TempDir()
			if location == "placed" {
				volume, ran := testvolume.Shared(t, testvolume.Movable)
				if ran {
					return
				}
				project = volume.Dir(t, "project")
			}
			writeTree(t, project, projectFiles)
			f := newPlacementFixture(t, Filesystem{CloneFile: testvolume.CopyAsClone})
			b, err := f.mgr.CreateWorkerWorkspace(t.Context(), project, "job")
			testutil.FailErr(t, "create worker", err)
			if (b.Preparation.PlacementFolder != "") != (location == "placed") {
				t.Fatalf("unexpected worker placement: %+v", b.Preparation)
			}
			save := replyWriter(t, f.state)
			evict := func() error { return EvictJobTree(t.Context(), b.Root, nil) }
			if bloblifecycle.ForDevice(branchLifecycleDataDir(b.Root)) == bloblifecycle.ForDevice(f.state) {
				t.Fatal("old blocking eviction would wait on the held capture")
			}
			func() {
				defer bloblifecycle.AcquirePublication(f.state)()
				err := evict()
				save()
				if _, statErr := os.Lstat(b.Root); !errors.Is(err, ErrBranchRetained) || statErr != nil {
					t.Fatalf("eviction during capture returned %v, worker after eviction: %v", err, statErr)
				}
			}()
			testutil.FailErr(t, "evict after capture", evict())
			if _, err := os.Lstat(b.Root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("worker after eviction: %v", err)
			}
		})
	}
}

func replyWriter(t *testing.T, state string) func() {
	t.Helper()
	ctx := t.Context()
	handle := testdbfixture.Open(t, "replies.db")
	testdbseed.InsertProjectRoot(t, handle, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(handle)
	st.SetDataDir(state)
	session, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	turn, err := st.Turns.BeginTurn(ctx, store.TurnStart{SessionID: session.ID, ProjectID: session.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}"})
	testutil.FailErr(t, "begin turn", err)
	iteration := 0
	return func() {
		iteration++
		_, err := st.Turns.SettleModelOutput(ctx, store.ModelOutput{
			ID: uuid.NewString(), TurnAttemptID: turn.Attempt.ID, SessionID: session.ID,
			Iteration: iteration, MessageID: uuid.NewString(), Content: "Saved during cleanup.",
		})
		testutil.FailErr(t, "save reply", err)
		got, err := st.Turns.SettledModelOutputIteration(ctx, turn.Attempt.ID)
		testutil.FailErr(t, "read saved reply", err)
		if got != iteration {
			t.Fatalf("saved iteration %d, want %d", got, iteration)
		}
	}
}
