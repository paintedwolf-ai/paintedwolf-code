package assembly

import (
	"context"
	"errors"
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

type coordDeniedRecorderStub struct {
	notice     inject.CoordinationDeniedNotice
	key        string
	committed  string
	prepareErr error
}

func (s *coordDeniedRecorderStub) PrepareCoordinationDenied(context.Context, *api.Session) (inject.CoordinationDeniedNotice, string, bool, error) {
	if s.prepareErr != nil {
		return inject.CoordinationDeniedNotice{}, "", false, s.prepareErr
	}
	if s.committed == s.key {
		return inject.CoordinationDeniedNotice{}, "", false, nil
	}
	return s.notice, s.key, true, nil
}

func (s *coordDeniedRecorderStub) CommitCoordinationDenied(_ context.Context, _, deliveryKey string) error {
	s.committed = deliveryKey
	return nil
}

func TestCoordinatorReceivesTypedNoticeOnceWhenCoordinationDeniedWithWorkersRunning(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..", "..")
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	inj := prompts.NewInjectRenderer(pe)

	rec := &coordDeniedRecorderStub{
		notice: inject.CoordinationDeniedNotice{
			RuleName:       "approvals/rules/deny-coordination",
			RuleScope:      "project",
			RunningWorkers: 2,
			OpenWorkers:    2,
		},
		key: "approvals/rules/deny-coordination|project",
	}
	deps := AssemblyDeps{
		Prompts:    pe,
		Injects:    inj,
		Limits:     func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		Deliveries: Deliveries{CoordinationDenied: rec},
	}
	sess := &api.Session{
		ID: "coord-denied-notice", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: "coordinator", WorkspacePath: t.TempDir(),
	}

	eng := &AssemblyEngine{}
	eng.SetDeps(withTestTurnReader(deps))

	findNotice := func(msgs []api.Message) string {
		for _, m := range msgs {
			if m.Role == api.MessageRoleSystem && m.Origin == api.MessageOriginHost && strings.Contains(m.Content, "approvals/rules/deny-coordination") {
				if m.Authority != api.ContentAuthoritySystem || m.TrustTier != api.ContentTrustTierTrusted {
					t.Fatalf("notice authority/trust = %q/%q, want system/trusted", m.Authority, m.TrustTier)
				}
				return m.Content
			}
		}
		return ""
	}

	// Turn 0 (transient prepare failure): turn succeeds without losing the turn,
	// and notice is NOT committed so the next turn retries delivery.
	rec.prepareErr = errors.New("transient store timeout")
	eng.BeginPromptTurn(sess.ID, "")
	msgs0, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages under transient prepare error failed turn: %v", err)
	}
	if got := findNotice(msgs0); got != "" {
		t.Fatalf("unexpected notice during prepare error: %q", got)
	}
	if err := eng.CommitTurnContext(context.Background(), sess.ID, "resp-0"); err != nil {
		t.Fatalf("CommitTurnContext after prepare error: %v", err)
	}
	if rec.committed != "" {
		t.Fatalf("notice committed despite prepare failure: %q", rec.committed)
	}
	rec.prepareErr = nil

	// Turn 1 (uncommitted): notice is delivered.
	eng.BeginPromptTurn(sess.ID, "")
	msgs1, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages 1: %v", err)
	}
	notice1 := findNotice(msgs1)
	if notice1 == "" || !strings.Contains(notice1, "2 worker rounds") {
		t.Fatalf("turn 1 notice = %q, want 2 worker rounds", notice1)
	}

	// Turn 2 before commit (failed request): notice is replayed.
	eng.BeginPromptTurn(sess.ID, "")
	msgs2, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages 2: %v", err)
	}
	if findNotice(msgs2) == "" {
		t.Fatal("uncommitted notice was not replayed on retry")
	}

	// Commit successful response -> turn 3 does NOT repeat the notice.
	if err := eng.CommitTurnContext(context.Background(), sess.ID, "resp-1"); err != nil {
		t.Fatalf("CommitTurnContext: %v", err)
	}
	eng.BeginPromptTurn(sess.ID, "")
	msgs3, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "status"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages 3: %v", err)
	}
	if got := findNotice(msgs3); got != "" {
		t.Fatalf("notice repeated after successful commit: %q", got)
	}
}
