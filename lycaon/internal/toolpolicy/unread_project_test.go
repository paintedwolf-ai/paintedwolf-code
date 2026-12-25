package toolpolicy

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// A call is refused under one code whichever of the project's facts is missing.
func TestCallIsRefusedWhileAProjectFactIsUnread(t *testing.T) {
	allowed := staticRuleEvaluator{outcome: &rules.RuleOutcome{Allowed: true}}
	unread := &noticeerr.UnreadError{Fact: "project settings", Notice: api.NoticeCodeProjectSettingsUnreadable, Cause: errors.New("disk I/O error")}
	sess := &api.Session{ID: "s1", ProjectID: "p1", Posture: api.SessionPostureBuild}
	if err := NewEngine(EngineDeps{Rules: allowed}).EvaluateInvoke(t.Context(), sess, "write", nil); err != nil {
		t.Fatalf("call with every fact read: %v", err)
	}
	for name, deps := range map[string]EngineDeps{
		"rules": {Rules: staticRuleEvaluator{err: unread}},
		"postures": {Rules: allowed, Postures: func(context.Context, *api.Session) (PostureRegistry, error) {
			return nil, unread
		}},
		"root count": {Rules: allowed, ProjectRootCount: func(context.Context, *api.Session) (int, error) {
			return 0, unread
		}},
		"overlay roots": {Rules: allowed, OverlayRootPaths: func(context.Context, *api.Session) ([]string, error) {
			return nil, unread
		}},
	} {
		t.Run(name, func(t *testing.T) {
			err := NewEngine(deps).EvaluateInvoke(t.Context(), sess, "write", nil)
			if refusal, ok := guidance.RefusalFromError(err); !ok || refusal.Code() != policycode.ProjectSettingsUnreadable {
				t.Fatalf("err = %v", err)
			}
			deps.ToolLister = listInvoker{metas: []tools.ToolMeta{{Name: "read"}}}
			if listed, err := NewEngine(deps).ListForPrompt(t.Context(), sess, "coordinator"); !errors.Is(err, unread) {
				t.Fatalf("tools offered without the fact = %v, %v", listed, err)
			}
		})
	}
}
