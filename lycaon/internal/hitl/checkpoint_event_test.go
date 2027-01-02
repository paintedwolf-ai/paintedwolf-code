package hitl_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func storedPlan(command string, band api.ConsequenceBand, code api.ConsequenceCode) map[string]any {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
		},
		Presentation: hitl.ActionPresentation{
			Command: command,
		},
	}
	presentation, reasons := approvalPlanPresentation()
	presentation.Tool = "command"
	presentation.Command = command
	presentation.Impact = "Run this command."
	presentation.ConsequenceBand = string(band)
	presentation.ConsequenceCode = string(code)
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectAction, Title: "Approval needed",
		Targets: []hitl.ApprovalTarget{{Kind: "action", Label: command}},
	}, presentation, reasons, []hitl.ApprovalOption{hitl.CurrentActionOption()}, hitl.FaceContext{})
	if err != nil {
		panic(err)
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		panic(err)
	}
	var stored map[string]any
	if err := json.Unmarshal(encoded, &stored); err != nil {
		panic(err)
	}
	return stored
}

func TestStoredToolApprovalEventProjectsImmutablePlan(t *testing.T) {
	event := hitl.StoredCheckpointToEvent(hitl.StoredCheckpoint{
		ID: "checkpoint-1", SessionID: "child-session", Kind: api.CheckpointKindToolApproval,
		Status: api.CheckpointStatusPending, CreatedAt: time.Now().UTC(),
		Payload: map[string]any{"approval_plan": storedPlan("git push origin main", "", "")},
	})
	if event.SessionID != "child-session" || event.ToolApproval == nil {
		t.Fatalf("event = %+v", event)
	}
	if got := event.ToolApproval.Plan.Presentation.Command; got != "git push origin main" {
		t.Fatalf("command = %q", got)
	}
	if got := event.ToolApproval.Plan.Subject.Targets[0].Label; got != "git push origin main" {
		t.Fatalf("subject = %q", got)
	}
}

func TestStoredCheckpointConsequenceBandRoundTrip(t *testing.T) {
	event := hitl.StoredCheckpointToEvent(hitl.StoredCheckpoint{
		ID: "checkpoint-2", SessionID: "sess", Kind: api.CheckpointKindToolApproval,
		Status: api.CheckpointStatusPending, CreatedAt: time.Now().UTC(),
		Payload: map[string]any{"approval_plan": storedPlan("publish", api.ConsequenceBandHighRisk, api.ConsequenceCodeSecret)},
	})
	presentation := event.ToolApproval.Plan.Presentation
	if presentation.ConsequenceBand != api.ConsequenceBandHighRisk || presentation.ConsequenceCode != api.ConsequenceCodeSecret {
		t.Fatalf("presentation = %+v", presentation)
	}
}

func TestStoredCheckpointPayloadConsequenceOverrideRoundTrip(t *testing.T) {
	event := hitl.StoredCheckpointToEvent(hitl.StoredCheckpoint{
		ID: "checkpoint-4", SessionID: "sess", Kind: api.CheckpointKindToolApproval,
		Status: api.CheckpointStatusPending, CreatedAt: time.Now().UTC(),
		Payload: map[string]any{
			"approval_plan":    storedPlan("git status", api.ConsequenceBandStandard, ""),
			"consequence_band": string(api.ConsequenceBandHighRisk),
			"consequence_code": string(api.ConsequenceCodeDetection),
		},
	})
	if event.ToolApproval.ConsequenceBand != api.ConsequenceBandHighRisk {
		t.Fatalf("payload band = %q want high_risk", event.ToolApproval.ConsequenceBand)
	}
	if event.ToolApproval.ConsequenceCode != api.ConsequenceCodeDetection {
		t.Fatalf("payload code = %q want detection", event.ToolApproval.ConsequenceCode)
	}
	if event.ToolApproval.Plan.Presentation.ConsequenceBand != api.ConsequenceBandStandard {
		t.Fatalf("plan band = %q want standard", event.ToolApproval.Plan.Presentation.ConsequenceBand)
	}
}

func TestStoredCheckpointRepeatRoundTrip(t *testing.T) {
	event := hitl.StoredCheckpointToEvent(hitl.StoredCheckpoint{
		ID: "checkpoint-repeat", SessionID: "sess", Kind: api.CheckpointKindToolApproval,
		Status: api.CheckpointStatusPending, CreatedAt: time.Now().UTC(),
		Payload: map[string]any{
			"approval_plan": storedPlan("aws s3 rb s3://b", "", ""),
			"repeat": map[string]any{
				"reason_key":         "authority_misuse:aws-cli/s3-remove-bucket",
				"count":              3,
				"subjects":           []any{"aws s3 rb s3://a"},
				"subjects_truncated": false,
				"suppressed_count":   1,
			},
		},
	})
	if event.ToolApproval == nil || event.ToolApproval.Repeat == nil {
		t.Fatal("repeat missing from event")
	}
	got := event.ToolApproval.Repeat
	if got.Count != 3 || got.ReasonKey != "authority_misuse:aws-cli/s3-remove-bucket" {
		t.Fatalf("repeat = %+v", got)
	}
	if len(got.Subjects) != 1 || got.Subjects[0] != "aws s3 rb s3://a" {
		t.Fatalf("subjects = %+v", got.Subjects)
	}
	if got.SuppressedCount != 1 {
		t.Fatalf("suppressed = %d want 1", got.SuppressedCount)
	}
}

func TestStoredCheckpointDoesNotExposeAuthorityDeltas(t *testing.T) {
	const (
		sentinelGrantID    = "internal-grant-sentinel-id"
		sentinelGrantTitle = "internal-grant-title-sentinel"
	)
	action := hitl.ProposedAction{
		Invocation:   hitl.ActionInvocation{Tool: "command"},
		Presentation: hitl.ActionPresentation{Command: "make test"},
		Scope:        hitl.ActionScope{SessionID: "sess"},
	}
	presentation, reasons := approvalPlanPresentation()
	presentation.Tool = "command"
	presentation.Command = "make test"
	presentation.Impact = "Run make test."
	grant := hitl.ApprovalGrant{
		ID:              sentinelGrantID,
		Scope:           hitl.ApprovalGrantScopeChat,
		ChatSessionID:   "sess",
		Title:           sentinelGrantTitle,
		ElevatedEffects: []api.ElevatedAccessEffect{api.ElevatedAccessEffectHostExecution},
	}
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectAction, Title: "Approval needed",
		Targets: []hitl.ApprovalTarget{{Kind: "action", Label: "make test"}},
	}, presentation, reasons, []hitl.ApprovalOption{
		hitl.CurrentActionOption(),
		{
			ID: "chat_lease", Kind: hitl.ApprovalOptionLease, Scope: hitl.ApprovalGrantScopeChat, Rung: hitl.ApprovalRungChat,
			Title: hitl.TitleAllowForThisChat, Coverage: "make test", ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "the command changes",
			DecisionAction: hitl.ApprovalOptionApprove,
			Authority:      []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &grant}},
		},
	}, hitl.FaceContext{})
	testutil.FailErr(t, "NewApprovalPlan", err)
	storedBytes, err := json.Marshal(plan)
	testutil.FailErr(t, "marshal stored plan", err)
	if !strings.Contains(string(storedBytes), sentinelGrantID) || !strings.Contains(string(storedBytes), sentinelGrantTitle) {
		t.Fatalf("stored fixture missing internal authority sentinels: %s", string(storedBytes))
	}
	var stored map[string]any
	testutil.FailErr(t, "unmarshal stored plan", json.Unmarshal(storedBytes, &stored))

	event := hitl.StoredCheckpointToEvent(hitl.StoredCheckpoint{
		ID: "checkpoint-3", SessionID: "sess", Kind: api.CheckpointKindToolApproval,
		Status: api.CheckpointStatusPending, CreatedAt: time.Now().UTC(),
		Payload: map[string]any{"approval_plan": stored},
	})
	if event.ToolApproval == nil || len(event.ToolApproval.Plan.Options) != 2 {
		t.Fatalf("options = %+v", event.ToolApproval)
	}
	if event.ToolApproval.Plan.Options[0].ID != "approve_current_action" || event.ToolApproval.Plan.Options[1].ID != "chat_lease" {
		t.Fatalf("option IDs = %+v", event.ToolApproval.Plan.Options)
	}
	if want := []api.ElevatedAccessEffect{api.ElevatedAccessEffectHostExecution}; !slices.Equal(event.ToolApproval.Plan.ElevatedEffects, want) {
		t.Fatalf("elevated effects = %v, want %v", event.ToolApproval.Plan.ElevatedEffects, want)
	}
	wireBytes, err := json.Marshal(event)
	testutil.FailErr(t, "marshal wire event", err)
	wireJSON := string(wireBytes)
	for _, forbidden := range []string{sentinelGrantID, sentinelGrantTitle, `"authority"`} {
		if strings.Contains(wireJSON, forbidden) {
			t.Fatalf("public checkpoint event leaked internal authority field %q: %s", forbidden, wireJSON)
		}
	}
}
