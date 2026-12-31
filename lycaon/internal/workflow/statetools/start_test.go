package statetools

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workflow/lifecycle"
	"github.com/lycaon/lycaon/pkg/api"
)

type startSessions struct{ root string }

func (s startSessions) Get(context.Context, string) (*api.Session, error) {
	return &api.Session{WorkspacePath: s.root}, nil
}

func registerStart(t *testing.T, root string) *tools.DefaultRegistry {
	t.Helper()
	reg := tools.NewDefaultRegistry()
	if err := RegisterStateTools(reg, StateToolDeps{Starts: &lifecycle.Admission{}, Sessions: startSessions{root}}); err != nil {
		t.Fatalf("RegisterStateTools failed: %v", err)
	}
	return reg
}

func TestStateStartRefusesIncompleteWorkflowIdentity(t *testing.T) {
	root := t.TempDir()
	reg := registerStart(t, root)
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session"}, Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}}}}
	for _, tc := range []struct {
		args    map[string]any
		wantSub string
	}{
		{nil, "workflow_id"},
		{map[string]any{"workflow_id": "requested"}, "workflow_version"},
		{map[string]any{"workflow_version": "1.0.0"}, "workflow_id"},
	} {
		out, err := reg.Run(t.Context(), "state_start", tc.args, tctx)
		if err == nil || out != "" {
			t.Fatalf("state_start accepted %v output=%q", tc.args, out)
		}
		if !strings.Contains(err.Error(), tc.wantSub) {
			t.Fatalf("state_start(%v) err = %q, want mention of %q", tc.args, err.Error(), tc.wantSub)
		}
	}
}

func TestStateStartRefusesUnboundInvocation(t *testing.T) {
	reg := registerStart(t, t.TempDir())
	if out, err := reg.Run(t.Context(), "state_start", map[string]any{"workflow_id": "requested", "workflow_version": "1.0.0"}, tools.ToolContext{}); err == nil || out != "" {
		t.Fatalf("state_start accepted unbound invocation output=%q err=%v", out, err)
	}
}

func TestStateToolsRequireWorkflowAdmission(t *testing.T) {
	if err := RegisterStateTools(tools.NewDefaultRegistry(), StateToolDeps{}); err == nil {
		t.Fatal("registered state_start without workflow admission")
	}
}
