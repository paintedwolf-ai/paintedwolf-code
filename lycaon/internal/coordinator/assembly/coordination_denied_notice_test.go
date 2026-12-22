package assembly

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCoordinatorReceivesTypedNoticeWhenCoordinationDeniedWithWorkersRunning(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..", "..")
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	inj := prompts.NewInjectRenderer(pe)

	deps := AssemblyDeps{
		Prompts: pe,
		Injects: inj,
		Limits:  func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		CoordinationDenied: func(context.Context, *api.Session) (inject.CoordinationDeniedNotice, bool, error) {
			return inject.CoordinationDeniedNotice{
				RuleName:       "approvals/rules/deny-coordination",
				RuleScope:      "project",
				RunningWorkers: 2,
				OpenWorkers:    2,
			}, true, nil
		},
	}
	sess := &api.Session{
		ID: "coord-denied-notice", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, WorkspacePath: t.TempDir(),
	}

	eng := &AssemblyEngine{}
	eng.SetDeps(withTestTurnReader(deps))
	eng.BeginPromptTurn(sess.ID, "")
	msgs, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{
		{Role: api.MessageRoleUser, Content: "status"},
	}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages: %v", err)
	}

	var notice string
	for _, m := range msgs {
		if m.Role == api.MessageRoleSystem && m.Origin == api.MessageOriginHost && strings.Contains(m.Content, "approvals/rules/deny-coordination") {
			notice = m.Content
			if m.Authority != api.ContentAuthoritySystem || m.TrustTier != api.ContentTrustTierTrusted {
				t.Fatalf("notice authority/trust = %q/%q, want system/trusted", m.Authority, m.TrustTier)
			}
			break
		}
	}
	if notice == "" {
		t.Fatalf("coordinator did not receive typed coordination-denied notice in %d messages", len(msgs))
	}
	if !strings.Contains(notice, "2 worker rounds") {
		t.Fatalf("notice did not state 2 running workers: %q", notice)
	}
}
