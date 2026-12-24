package readerseam

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/wiring"
)

// A chat that goes on after a rule changed is told of the same records as a
// chat that starts under that rule.
func TestReusedSessionPromptFollowsRecordRules(t *testing.T) {
	mock := &requests{}
	h := wiring.BuildForTest(t, wiring.WithLLMClient(mock))
	h.Start(t)
	ctx := context.Background()
	dir := t.TempDir()
	contractcheck.FailErr(t, "write fixture file", os.WriteFile(filepath.Join(dir, "README.md"), []byte("fixture\n"), 0o600))
	gittest.InitCommit(t, dir, "fixture")
	approvals := h.Server.Admin.Settings.Service.Approvals
	deny := func(kinds ...recordrelations.Kind) {
		var config settings.ApprovalConfig
		for _, kind := range kinds {
			config.Rules = append(config.Rules, settings.ApprovalRule{Category: settings.ApprovalCategoryRecords, Pattern: string(kind), Effect: settings.ApprovalEffectDeny})
		}
		contractcheck.FailErr(t, "write the device's rules", approvals.PutGlobal(config))
	}
	first, err := h.CreateHarnessSession(t, api.CreateSessionRequest{ProviderID: "mock", Model: "mock"}, dir)
	contractcheck.FailErr(t, "create session", err)
	another := func() string {
		sess, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: first.ProjectID, ProviderID: "mock", Model: "mock"}, first.ProjectID)
		contractcheck.FailErr(t, "create another session", err)
		return sess.ID
	}
	standing := func(sessionID string) string {
		t.Helper()
		_, err := h.Sessions.Manager.Submissions.Prompt(ctx, sessionID, "Inspect current state")
		contractcheck.FailErr(t, "prompt", err)
		mock.mu.Lock()
		defer mock.mu.Unlock()
		last := mock.coordinator[len(mock.coordinator)-1]
		if last.Debug.SessionID != sessionID || last.Messages[0].Role != api.MessageRoleSystem {
			t.Fatalf("last request belongs to %s and starts with a %s message", last.Debug.SessionID, last.Messages[0].Role)
		}
		return last.Messages[0].Content
	}

	deny()
	reused := first.ID
	open := standing(reused)
	if !strings.Contains(open, "records.db") {
		t.Fatal("a coordinator who may read every record is not shown their database")
	}
	states := [][]recordrelations.Kind{recordrelations.Kinds()}
	for _, kind := range []recordrelations.Kind{recordrelations.SessionKind, recordrelations.CoordinationKind, recordrelations.ReviewKind, recordrelations.SandboxKind} {
		states = append(states, []recordrelations.Kind{kind})
	}
	var withheld string
	for _, denied := range states {
		deny(denied...)
		after := standing(reused)
		if after == open {
			t.Errorf("with %v denied, the chat keeps the prompt it had before", denied)
		}
		if fresh := standing(another()); after != fresh {
			t.Errorf("with %v denied, a reused chat and a new one are told different things:\n%s", denied, firstDifference(after, fresh))
		}
		if len(denied) == len(recordrelations.Kinds()) && strings.Contains(after, "records.db") {
			t.Error("a coordinator who may read no record is still shown their database")
		}
		if len(denied) == len(recordrelations.Kinds()) {
			withheld = after
		}
		deny()
		if standing(reused) != open {
			t.Errorf("after %v is allowed again, the prompt does not return to what it was", denied)
		}
	}

	h.Sessions.Manager.Profiles.SetRecordRules(func(context.Context, hitl.ActionScope) (map[recordrelations.Kind]bool, map[recordrelations.Kind]bool, error) {
		return nil, nil, errors.New("the rules cannot be read")
	})
	failed := standing(reused)
	if strings.Contains(failed, "records.db") {
		t.Error("with rules that cannot be read, the prompt still shows the records' database")
	}
	if failed == withheld {
		t.Error("with rules that cannot be read, the chat is told the same as when they deny every record")
	}
}

// The catalog in the prompt offers a project's skill while the reader has what
// the skill declares it needs.
func TestListedProjectSkillFollowsRecordRules(t *testing.T) {
	const about = "recall-what-was-said"
	mock := &requests{}
	// Without a decision engine the prompt lists the whole catalog.
	h := wiring.BuildForTest(t, wiring.WithLLMClient(mock), wiring.WithDecider(decide.Absent{}))
	h.Start(t)
	ctx := context.Background()
	dir := t.TempDir()
	folder := filepath.Join(dir, skills.ProjectSkillDirs()[0], about)
	contractcheck.FailErr(t, "create the skill's folder", os.MkdirAll(folder, 0o700))
	contractcheck.FailErr(t, "write the skill", os.WriteFile(filepath.Join(folder, "SKILL.md"),
		[]byte("---\nname: "+about+"\ndescription: Recall it.\nmetadata:\n  paintedwolf.any_of_relations: messages\n---\n\nQuery the messages.\n"), 0o600))
	gittest.InitCommit(t, dir, "fixture")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{ProviderID: "mock", Model: "mock"}, dir)
	contractcheck.FailErr(t, "create session", err)
	for _, readable := range []bool{true, false} {
		var config settings.ApprovalConfig
		if !readable {
			config.Rules = []settings.ApprovalRule{{Category: settings.ApprovalCategoryRecords, Pattern: string(recordrelations.SessionKind), Effect: settings.ApprovalEffectDeny}}
		}
		contractcheck.FailErr(t, "write the device's rules", h.Server.Admin.Settings.Service.Approvals.PutGlobal(config))
		_, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Inspect current state")
		contractcheck.FailErr(t, "prompt", err)
		mock.mu.Lock()
		last := mock.coordinator[len(mock.coordinator)-1]
		mock.mu.Unlock()
		if strings.Contains(last.SystemPrompt(), about) != readable {
			t.Errorf("messages readable = %t: the skill about them is listed = %t", readable, !readable)
		}
	}
}

func firstDifference(a, b string) string {
	left, right := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := range min(len(left), len(right)) {
		if left[i] != right[i] {
			return "reused: " + left[i] + "\nnew: " + right[i]
		}
	}
	return "one is longer"
}
