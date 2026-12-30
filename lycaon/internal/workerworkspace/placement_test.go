package workerworkspace_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestDescriptorsCheckEachWorkersDiskAtOneAddress(t *testing.T) {
	database, repos, projects, queue, tasks, project, primary, session := newTestEnv(t)
	state := db.DataDir(database)
	folder := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))
	testutil.FailErr(t, "create volume folder", os.Mkdir(folder, 0o700))
	mount := func(id string) {
		marker, err := json.Marshal(map[string]any{"format_version": 1, "id": id, "state_key": enginepaths.ProjectKey(state)})
		testutil.FailErr(t, "encode marker", err)
		testutil.FailErr(t, "switch disk", os.WriteFile(filepath.Join(folder, "placement.json"), marker, 0o600))
	}
	rows := workerplacement.Registry{FormatVersion: 1, Branches: map[string]string{}}
	key := enginepaths.ProjectKey(primary)
	for _, id := range []string{"a", "b"} {
		job, err := queue.EnqueueWithProjectID(t.Context(), project.ID, wire.WorkerTask{
			AgentType: "implementer", Prompt: id, Brief: id, ProjectID: project.ID, ParentSessionID: session.ID, WorkspacePath: primary,
			Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
		})
		testutil.FailErr(t, "enqueue", err)
		mount(id)
		rows.Folders = append(rows.Folders, workerplacement.Folder{ID: id, Path: folder, VolumeRoot: filepath.Dir(folder), Kind: workerplacement.KindVolumeRoot})
		rows.Branches[workerplacement.BranchKey(key, job)] = id
		raw, err := json.Marshal(rows)
		testutil.FailErr(t, "encode registry", err)
		testutil.FailErr(t, "write registry", os.WriteFile(filepath.Join(state, enginepaths.WorkerPlacementsFileName), raw, 0o600))
		root := filepath.Join(enginepaths.WorkerBranchesRootUnder(folder), key, job)
		testutil.FailErr(t, "create same-address tree", os.MkdirAll(root, 0o700))
		writeBranchMeta(t, root, project, true)
		workertest.BindBranch(t, database, job, root)
	}

	svc := workerworkspace.New(workerworkspace.Dependencies{
		DataDir: state, Database: database, Sessions: repos.Sessions, Tasks: tasks, Branches: queue.Branches, Projects: projects,
	})
	defer svc.Close()
	for _, id := range []string{"b", "a"} {
		mount(id)
		descs, err := svc.Descriptors(t.Context(), people.Person{ID: session.OwnerPersonID}, project.ID, session.ID)
		if err != nil || len(descs) != 2 {
			t.Fatalf("descriptors with %s mounted: %+v err=%v", id, descs, err)
		}
		for _, desc := range descs {
			if rows.Branches[workerplacement.BranchKey(key, desc.BindingJobID)] == id {
				if desc.State != workerworkspace.StateReady || len(desc.Roots) == 0 {
					t.Fatalf("current disk %s: %+v", id, desc)
				}
			} else if desc.State != workerworkspace.StateVolumeUnavailable || len(desc.Roots) != 0 {
				t.Fatalf("absent disk was read with %s mounted: %+v", id, desc)
			}
		}
	}
}
