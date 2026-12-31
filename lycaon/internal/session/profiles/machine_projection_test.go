package profiles

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hostresources"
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
