package toolpolicy

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/pkg/api"
)

// A call is refused under one code whichever of the project's facts is missing.
func TestCallIsRefusedWhileAProjectFactIsUnread(t *testing.T) {
	allowed := staticRuleEvaluator{outcome: &rules.RuleOutcome{Allowed: true}}
	sess := &api.Session{ID: "s1", ProjectID: "p1", Posture: api.SessionPostureBuild}
	if err := NewEngine(EngineDeps{Rules: allowed}).EvaluateInvoke(t.Context(), sess, "write", nil); err != nil {
		t.Fatalf("call with every fact read: %v", err)
	}
	for name, deps := range map[string]EngineDeps{
		"rules": {Rules: staticRuleEvaluator{err: project.ErrUnread}},
		"postures": {Rules: allowed, Postures: func(context.Context, *api.Session) (PostureRegistry, error) {
			return nil, project.ErrUnread
		}},
		"root count": {Rules: allowed, ProjectRootCount: func(context.Context, *api.Session) (int, error) {
			return 0, project.ErrUnread
		}},
		"overlay roots": {Rules: allowed, OverlayRootPaths: func(context.Context, *api.Session) ([]string, error) {
			return nil, project.ErrUnread
		}},
	} {
		t.Run(name, func(t *testing.T) {
			err := NewEngine(deps).EvaluateInvoke(t.Context(), sess, "write", nil)
			if refusal, ok := guidance.RefusalFromError(err); !ok || refusal.Code() != policycode.ProjectSettingsUnreadable {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
