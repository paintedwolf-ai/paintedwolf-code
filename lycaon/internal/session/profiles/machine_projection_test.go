package profiles

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/catalog"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProjectedSurfaceDoesNotDeliverPostureChanges(t *testing.T) {
	var posture, external int
	service := &Service{
		postureObserver:       func(context.Context, string, gate.Posture) { posture++ },
		externalObserver:      func(context.Context, string, gate.Posture, bool) { external++ },
		commandExternalHidden: func() bool { return true },
	}
	sess := &api.Session{ID: "chat"}
	projected := service.promptSurface(t.Context(), sess, nil, hostresources.Snapshot{}, hostresources.Reach{}, false, false)
	if posture != 0 || external != 0 {
		t.Fatal("projection delivered a posture observation")
	}
	normal := service.promptSurface(t.Context(), sess, nil, hostresources.Snapshot{}, hostresources.Reach{}, false, true)
	if projected.Fingerprint != normal.Fingerprint || !projected.CommandExternalHidden {
		t.Fatal("projection differs from normal prompt surface")
	}
	if posture != 1 || external != 1 {
		t.Fatal("normal turn lost posture observations")
	}
}

type flakyProjectReader struct {
	proj   *project.Project
	err    error
	failAt int
	calls  int
}

func (f *flakyProjectReader) Get(context.Context, string) (*project.Project, error) {
	f.calls++
	if f.calls == f.failAt {
		return nil, f.err
	}
	return f.proj, nil
}

func TestCompileAndProjectMachinePropagateSingleReadFailureAtEachRead(t *testing.T) {
	readErr := errors.New("project store read failed")
	proj := &project.Project{
		ID:    "proj-1",
		Roots: []project.Root{{ID: "r1", Label: "app", Path: t.TempDir(), IsPrimary: true}},
	}
	sess := &api.Session{ID: "s1", ProjectID: proj.ID}

	for _, tc := range []struct {
		name   string
		failAt int // 1 = Paths, 2 = ActivePath
	}{
		{name: "paths_read", failAt: 1},
		{name: "active_path_read", failAt: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, fnName := range []string{"CompileMachine", "ProjectMachine"} {
				reader := &flakyProjectReader{proj: proj, err: readErr, failAt: 0}
				ws := sessionscope.New(nil)
				ws.SetProjects(reader)
				svc := New(nil, &catalog.Service{}, ws)
				call := svc.CompileMachine
				if fnName == "ProjectMachine" {
					call = svc.ProjectMachine
				}

				// Good call before failure.
				before, err := call(t.Context(), sess, "coordinator")
				if err != nil || !before.Compiled() {
					t.Fatalf("%s before = (%+v, %v), want compiled without error", fnName, before, err)
				}

				// Single failed read at failAt must stop with the error and never return a compiled machine.
				reader.calls = 0
				reader.failAt = tc.failAt
				failed, err := call(t.Context(), sess, "coordinator")
				if !errors.Is(err, readErr) {
					t.Fatalf("%s failed err = %v, want %v", fnName, err, readErr)
				}
				if failed.Compiled() {
					t.Fatalf("%s failed returned compiled machine %+v, want uncompiled", fnName, failed)
				}

				// Good call after failure recovers cleanly.
				reader.failAt = 0
				after, err := call(t.Context(), sess, "coordinator")
				if err != nil || !after.Compiled() {
					t.Fatalf("%s after = (%+v, %v), want compiled without error", fnName, after, err)
				}
			}
		})
	}
}

func TestPromptSurfaceWriteAgentSeesOmitAllowPresence(t *testing.T) {
	mgr := &Service{}
	sess := &api.Session{ID: "s1", AgentType: "implementer"}
	snapshot := hostresources.Snapshot{Resources: []hostresources.State{{
		ID: "docker", Label: "Docker", Category: "Containers",
		Status: hostresources.StatusAvailable, HostSupport: hostresources.HostSupported,
		Access: hostresources.AccessAllow, Prompt: hostresources.PromptOmit,
		Surfaces: []hostresources.ExecutionSurface{hostresources.SurfaceProcessExec},
	}}}
	reach := hostresources.Reach{Surfaces: []hostresources.ExecutionSurface{hostresources.SurfaceProcessExec}}
	write := mgr.promptSurface(t.Context(), sess, nil, snapshot, reach, true, true)
	if len(write.HostResources) != 1 || write.HostResources[0].ID != "docker" {
		t.Fatalf("write-agent surface = %#v", write.HostResources)
	}
	if write.HostResources[0].Category != "Containers" {
		t.Fatalf("category = %q", write.HostResources[0].Category)
	}
	read := mgr.promptSurface(t.Context(), sess, nil, snapshot, reach, false, true)
	if len(read.HostResources) != 0 {
		t.Fatalf("read-only surface = %#v", read.HostResources)
	}
}
