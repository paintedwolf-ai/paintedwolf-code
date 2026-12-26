package workerworkspace_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMissingRecordedLaneCannotRestoreAnOlderJob(t *testing.T) {
	database, repos, projects, q, tasks, project, primary, sess := newTestEnv(t)
	records := workerrecords.New(database)
	actor := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
	w, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
	})
	testutil.FailErr(t, "create worker", err)
	id, err := q.EnqueueWithProjectID(t.Context(), project.ID, api.WorkerTask{
		AgentType: "implementer", Prompt: "edit", Brief: "edit", ProjectID: project.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue", err)
	_, err = records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "admit"}, w.WorkerID, workerrecords.RoundSpec{
		JobID: id, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round", err)
	previous := workertest.NewBranch(t, database)
	writeBranchMeta(t, previous, project, true)
	workertest.BindBranch(t, database, id, previous)
	root := filepath.Join(filepath.Dir(previous), "new-lane")
	_, err = records.RecordPreparation(t.Context(), actor, workerrecords.Op{ID: "prepare"}, w.WorkerID, workerrecords.Preparation{
		PreparationRef: root, BindingGeneration: 2,
	})
	testutil.FailErr(t, "record later lane", err)
	branches := &countingBranches{inner: q.Branches}
	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: tasks, Branches: branches, Projects: projects, Incarnations: branchgen.New(),
	})
	owner := people.Person{ID: sess.OwnerPersonID}
	desc, err := svc.DescriptorForJob(t.Context(), owner, project.ID, sess.ID, id)
	testutil.FailErr(t, "read missing lane", err)
	if desc.State != workerworkspace.StateRecovering || desc.Incarnation != "" || desc.BranchRoot != root {
		t.Errorf("missing lane = %+v", desc)
	}
	res, err := svc.Resolve(t.Context(), owner, project.ID, sess.ID, desc.WorkspaceKey, "", workerworkspace.IntentRestore)
	defer res.Release()
	var fault *workerworkspace.Fault
	if !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultUnavailable || branches.calls.Load() != 0 {
		t.Fatalf("restore reached %d jobs, returned %v", branches.calls.Load(), err)
	}
	testutil.FailErr(t, "restore lane", os.Mkdir(root, 0o700))
	writeBranchMeta(t, root, project, true)
	desc, err = svc.DescriptorForJob(t.Context(), owner, project.ID, sess.ID, id)
	testutil.FailErr(t, "read recovered lane", err)
	if desc.State != workerworkspace.StateReady || desc.BranchRoot != root || desc.Incarnation == "" {
		t.Fatalf("restored lane = %+v", desc)
	}
}
