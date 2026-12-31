package worker_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestApplyEnqueueDefaultsAllowsNoFolderWebResearcher(t *testing.T) {
	task := api.WorkerTask{
		AgentType: "web-researcher",
		Prompt:    "Research the question",
		Brief:     "Research the question",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeRead},
		ProjectID: "proj-1",
	}
	scope := project.ProjectScope{ProjectID: "proj-1", HasRoots: false}
	err := worker.ApplyEnqueueDefaults(&task, scope, worker.DefaultWorkersConfig())
	testutil.FailErr(t, "ApplyEnqueueDefaults", err)
}

func TestApplyEnqueueDefaultsWriteRequiresRoots(t *testing.T) {
	task := api.WorkerTask{
		AgentType: "implementer",
		Prompt:    "Update the project",
		Brief:     "Update the project",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		ProjectID: "proj-1",
	}
	scope := project.ProjectScope{ProjectID: "proj-1", HasRoots: false}
	if err := worker.ApplyEnqueueDefaults(&task, scope, worker.DefaultWorkersConfig()); err == nil {
		t.Fatal("expected write without roots to fail")
	}
}

func TestApplyEnqueueDefaultsRequiresAgentType(t *testing.T) {
	task := api.WorkerTask{
		Prompt:    "Inspect the project",
		Brief:     "Inspect the project",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeRead},
		ProjectID: "proj-1",
	}
	scope := project.ProjectScope{ProjectID: "proj-1", HasRoots: false}
	if err := worker.ApplyEnqueueDefaults(&task, scope, worker.DefaultWorkersConfig()); err == nil {
		t.Fatal("expected missing agent_type to fail")
	}
}

func TestApplyEnqueueDefaultsRequiresInstructions(t *testing.T) {
	scope := project.ProjectScope{ProjectID: "proj-1", HasRoots: false}
	valid := api.WorkerTask{
		AgentType: "repo-researcher",
		Prompt:    "Inspect the project",
		Brief:     "Inspect the project",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeRead},
		ProjectID: "proj-1",
	}
	accepted := valid
	if err := worker.ApplyEnqueueDefaults(&accepted, scope, worker.DefaultWorkersConfig()); err != nil {
		t.Fatalf("valid task unexpectedly rejected: %v", err)
	}
	for name, mutate := range map[string]func(*api.WorkerTask){
		"prompt": func(task *api.WorkerTask) { task.Prompt = "" },
		"brief":  func(task *api.WorkerTask) { task.Brief = "" },
	} {
		t.Run(name, func(t *testing.T) {
			task := valid
			mutate(&task)
			err := worker.ApplyEnqueueDefaults(&task, scope, worker.DefaultWorkersConfig())
			if err == nil {
				t.Fatalf("expected missing %s to fail", name)
			}
			if !strings.Contains(strings.ToLower(err.Error()), name) {
				t.Fatalf("missing %s failed for unexpected reason: %v", name, err)
			}
		})
	}
}
