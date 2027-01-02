package guard_test

import (
	"context"
	"time"

	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/ledgertest"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEvaluateCoordinatorCloseoutGrounding_blocksUnobservedPath(t *testing.T) {
	root := t.TempDir()
	sess := &api.Session{ID: "parent-1", WorkspacePath: root}
	grepJSON := `{"matches":[{"path":"internal/retention.go","line":1,"content":"package retention"}]}`
	child := []api.Message{
		{
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{Name: "grep", ID: "c1", Args: map[string]any{"path": ".", "pattern": "DELETE"}}},
		},
		{Role: api.MessageRoleTool, Content: grepJSON, ToolResult: &api.ToolResult{Content: grepJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	envelope := `<task job_id="j1" child_session_id="child-1" agent_type="` + orchestration.ProfileRepoResearcher + `" state="complete">
<task_result>done</task_result>
</task>`
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "go"},
		{Role: api.MessageRoleTool, Content: envelope, WorkerSummary: &api.WorkerSummaryMeta{
			ChildSessionID: "child-1",
			Status:         api.WorkerSummaryStatusComplete,
		}},
	}
	lookup := func(id string) []api.Message {
		if id == "child-1" {
			return child
		}
		return nil
	}
	ledger := ledgertest.CloseoutReader(root, []guidance.EvidenceLeg{{ChildSessionID: "child-1"}}, lookup)
	report := markdownDraft(`A phantom path [phantom.go:1 "package phantom"].`)
	verdict, err := guard.EvaluateCoordinatorCloseoutGrounding(
		context.Background(), ledger, sess, history, "implement_synthesis", report, evidence.CitationRoots{ProjectDir: root},
	)
	testutil.FailErr(t, "guard.EvaluateCoordinatorCloseoutGrounding failed", err)
	if verdict.Code != policycode.SynthHandleNotInLegs.String() {
		t.Fatalf("code=%q want %q", verdict.Code, policycode.SynthHandleNotInLegs)
	}
	if verdict.Grounding == nil || verdict.Grounding.Traced {
		t.Fatalf("grounding=%+v want traced=false", verdict.Grounding)
	}
}

func TestEvaluateCoordinatorCloseoutGroundingURLMismatchRequiresRepair(t *testing.T) {
	root := t.TempDir()
	sess := &api.Session{ID: "parent-1", WorkspacePath: root}
	grepJSON := `{"matches":[{"path":"internal/retention.go","line":1,"content":"package retention"}]}`
	child := []api.Message{
		{
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{Name: "grep", ID: "c1", Args: map[string]any{"path": ".", "pattern": "retention"}}},
		},
		{Role: api.MessageRoleTool, Content: grepJSON, ToolResult: &api.ToolResult{Content: grepJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	envelope := `<task job_id="j1" child_session_id="child-1" agent_type="` + orchestration.ProfileRepoResearcher + `" state="complete">
<task_result>done</task_result>
</task>`
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "go"},
		{Role: api.MessageRoleTool, Content: envelope, WorkerSummary: &api.WorkerSummaryMeta{
			ChildSessionID: "child-1",
			Status:         api.WorkerSummaryStatusComplete,
		}},
	}
	lookup := func(id string) []api.Message {
		if id == "child-1" {
			return child
		}
		return nil
	}
	ledger := ledgertest.CloseoutReader(root, []guidance.EvidenceLeg{{ChildSessionID: "child-1"}}, lookup)
	report := markdownDraft(`Retention surveyed [internal/retention.go:1 "package retention"], per [the doc](https://unobserved.example/doc).`)
	verdict, err := guard.EvaluateCoordinatorCloseoutGrounding(
		context.Background(), ledger, sess, history, "implement_synthesis", report, evidence.CitationRoots{ProjectDir: root},
	)
	testutil.FailErr(t, "guard.EvaluateCoordinatorCloseoutGrounding failed", err)
	if verdict.Code != policycode.SynthUrlNotObserved.String() || len(verdict.UnobservedURLs) != 1 {
		t.Fatalf("URL verdict = %+v want unobserved URL repair", verdict)
	}
	if verdict.Grounding == nil || verdict.Grounding.Traced {
		t.Fatalf("unobserved URL grounding = %+v want untraced", verdict.Grounding)
	}
}

func TestEvaluateCoordinatorCloseoutGrounding_passesGroundedPath(t *testing.T) {
	root := t.TempDir()
	sess := &api.Session{ID: "parent-1", WorkspacePath: root}
	grepJSON := `{"matches":[{"path":"internal/retention.go","line":1,"content":"package retention"}]}`
	child := []api.Message{
		{
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{Name: "grep", ID: "c1", Args: map[string]any{"path": ".", "pattern": "DELETE"}}},
		},
		{Role: api.MessageRoleTool, Content: grepJSON, ToolResult: &api.ToolResult{Content: grepJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	envelope := `<task job_id="j1" child_session_id="child-1" agent_type="` + orchestration.ProfileRepoResearcher + `" state="complete">
<task_result>done</task_result>
</task>`
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "go"},
		{Role: api.MessageRoleTool, Content: envelope, WorkerSummary: &api.WorkerSummaryMeta{
			ChildSessionID: "child-1",
			Status:         api.WorkerSummaryStatusComplete,
		}},
	}
	lookup := func(id string) []api.Message {
		if id == "child-1" {
			return child
		}
		return nil
	}
	ledger := ledgertest.CloseoutReader(root, []guidance.EvidenceLeg{{ChildSessionID: "child-1"}}, lookup)
	report := markdownDraft(`Retention surveyed [internal/retention.go:1 "package retention"].`)
	verdict, err := guard.EvaluateCoordinatorCloseoutGrounding(
		context.Background(), ledger, sess, history, "implement_synthesis", report, evidence.CitationRoots{ProjectDir: root},
	)
	testutil.FailErr(t, "guard.EvaluateCoordinatorCloseoutGrounding failed", err)
	if strings.TrimSpace(verdict.Code) != "" {
		t.Fatalf("code=%q want pass", verdict.Code)
	}
	if verdict.Grounding == nil || !verdict.Grounding.Traced {
		t.Fatalf("grounding=%+v want traced", verdict.Grounding)
	}
}

func TestEvaluateCoordinatorCloseoutGrounding_investigateSurface(t *testing.T) {
	root := t.TempDir()
	sess := &api.Session{ID: "parent-1", WorkspacePath: root}
	readJSON := `{"content":"package foo\n","path":"internal/foo.go"}`
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "go"},
		{
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{Name: "read", ID: "r1", Args: map[string]any{"path": "internal/foo.go"}}},
		},
		{Role: api.MessageRoleTool, Content: readJSON, ToolResult: &api.ToolResult{Content: readJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	ledger := investigateLedgerReader{root: root, sessionID: sess.ID, msgs: history[1:]}
	report := markdownDraft(`Missing [internal/missing.go:1 "x"].`)
	verdict, err := guard.EvaluateCoordinatorCloseoutGrounding(
		context.Background(), ledger, sess, history, toolcontract.SurfaceImplementInvestigate, report, evidence.CitationRoots{ProjectDir: root},
	)
	testutil.FailErr(t, "guard.EvaluateCoordinatorCloseoutGrounding failed", err)
	if verdict.Code != policycode.InvestHandleNotObserved.String() {
		t.Fatalf("code=%q want %q", verdict.Code, policycode.InvestHandleNotObserved)
	}
}

func TestEvaluateCoordinatorCloseoutGrounding_investigateCoordinatorEvidence(t *testing.T) {
	root := t.TempDir()
	sess := &api.Session{ID: "parent-1", WorkspacePath: root}
	readJSON := `{"content":"1|package foo\n","path":"internal/foo.go","offset":1,"end_line":1}`
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "research"},
		{
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{Name: "read", ID: "r1", Args: map[string]any{"path": "internal/foo.go"}}},
		},
		{Role: api.MessageRoleTool, Content: readJSON, ToolResult: &api.ToolResult{Content: readJSON, Outcome: api.ToolResultOutcomeCompleted}},
	}
	ledger := investigateLedgerReader{root: root, sessionID: sess.ID, msgs: history[1:]}
	report := markdownDraft(`Found foo [internal/foo.go:1 "package foo"].`)
	verdict, err := guard.EvaluateCoordinatorCloseoutGrounding(
		context.Background(), ledger, sess, history, toolcontract.SurfaceImplementInvestigate, report, evidence.CitationRoots{ProjectDir: root},
	)
	testutil.FailErr(t, "guard.EvaluateCoordinatorCloseoutGrounding failed", err)
	if strings.TrimSpace(verdict.Code) != "" {
		t.Fatalf("code=%q want pass", verdict.Code)
	}
	if verdict.Grounding == nil || !verdict.Grounding.Traced {
		t.Fatalf("grounding=%+v want traced", verdict.Grounding)
	}
}

func TestFormatCloseoutGroundingReject_rendersFullCitationKick(t *testing.T) {
	t.Parallel()
	rejectFmt := coordinatorRejectFmt(t)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader coordinator", err)
	render := func(kickID string, data map[string]any) string {
		out, err := engine.RenderKick(context.Background(), reader, strings.TrimSpace(kickID), data)
		if err != nil || strings.TrimSpace(out) == "" {
			return ""
		}
		return strings.TrimSpace(out)
	}
	const draft = "Painted Wolf Code is a local-first AI coding agent."
	nudge, err := guard.FormatCloseoutGroundingReject(
		t.Context(),
		rejectFmt,
		render,
		"coordinator-citation-grounding",
		1,
		3,
		&oar.Decision{Code: policycode.InvestHandleNotObserved, Data: map[string]any{
			"offenders_sample":         "missing.go:1 (\"fabricated\")",
			"offender_count":           1,
			"observed_handles_sample":  "leg-a:list#1, leg-b:read#2",
			"observed_handles_omitted": 4,
			"observed_paths_sample":    "src/coropa, src/coropa/main.go",
			"observed_paths_omitted":   7,
			"repair_targets":           []map[string]any{{"id": "c2", "token": "missing.go:1", "defect": "not_observed", "web_link": false}},
			"repair_observations":      `[{"evidence":"git_receipt#1","tool":"git_commit"}]`,
		}},
		draft,
	)
	testutil.FailErr(t, "guard.FormatCloseoutGroundingReject failed", err)
	for _, want := range []string{"c2", "missing.go:1"} {
		if !strings.Contains(nudge, want) {
			t.Errorf("nudge lost supplied %q; got:\n%s", want, nudge)
		}
	}
	if strings.Count(nudge, "[host:coordinator-citation-grounding]") != 1 {
		t.Fatalf("expected single host marker, got %q", nudge)
	}
}

func markdownDraft(markdown string) guidance.CloseoutDraft {
	return guidance.ParseCloseoutDraft(markdown, citationmd.Options{})
}

type investigateLedgerReader struct {
	root      string
	sessionID string
	msgs      []api.Message
}

func (r investigateLedgerReader) LoadLedger(_ context.Context, sessionID string) (evidence.Ledger, error) {
	if sessionID != r.sessionID {
		return evidence.Ledger{}, nil
	}
	return ledgertest.BuildFromMessages(r.root, r.msgs), nil
}

func (investigateLedgerReader) WorkerLegs(context.Context, string, time.Time) ([]guidance.EvidenceLeg, error) {
	return nil, nil
}

func (investigateLedgerReader) WatchMatches(context.Context, string, time.Time) ([]string, error) {
	return nil, nil
}

// [OAR-COPY-1] Closeout retry combines the live retry header with frozen policy copy.
func TestCloseoutGroundingKeepsFrozenCopy(t *testing.T) {
	coordinatorRejectFmt(t)
	d := &oar.Decision{Code: policycode.InvestHandleNotObserved, Copy: map[string]string{"what": "Observed 3 missing handles", "fix": "Keep {{ count }} literal"}, Data: map[string]any{"count": 99}}
	text, err := guard.FormatCloseoutGroundingReject(t.Context(), nil, nil, "", 1, 3, d, "draft")
	testutil.FailErr(t, "render frozen closeout retry", err)
	if !strings.Contains(text, "Observed 3 missing handles") || !strings.Contains(text, "{{ count }}") {
		t.Fatalf("lost frozen closeout copy: %s", text)
	}
}

func TestEvaluateCoordinatorCloseoutGrounding_passesPresentableArtifactFromLedgerRecord(t *testing.T) {
	root := t.TempDir()
	sess := &api.Session{ID: "parent-1", WorkspacePath: root}
	const artifactID = "d4227e02-d67d-4683-b819-3c5c56390106"
	tuiJSON := `{"ok":true,"stages":[{"command":"python3 tic_tac_toe.py","exit_code":0}],"terminal_capture":{"surface":"tui","artifact_id":"` + artifactID + `","snapshot":{"lines":["Tic-Tac-Toe"]}}}`
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "show me a screenshot"},
		{
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{Name: "command", ID: "c1", Args: map[string]any{"command": "python3 tic_tac_toe.py", "terminal_capture": map[string]any{}}}},
		},
		{
			Role:    api.MessageRoleTool,
			Content: tuiJSON,
			ToolResult: &api.ToolResult{
				Tool:       "command",
				ToolCallID: "c1",
				Content:    tuiJSON,
				Outcome:    api.ToolResultOutcomeCompleted,
				Visual:     &api.VisualArtifact{ID: artifactID, Source: api.VisualArtifactSourceCapture, Mime: "image/png"},
			},
		},
	}
	ledger := investigateLedgerReader{root: root, sessionID: sess.ID, msgs: history[1:]}
	report := markdownDraft("Here is the terminal capture:\n\n[artifact:" + artifactID + "]")
	verdict, err := guard.EvaluateCoordinatorCloseoutGrounding(
		t.Context(), ledger, sess, history, toolcontract.SurfaceImplementInvestigate, report, evidence.CitationRoots{ProjectDir: root},
	)
	testutil.FailErr(t, "guard.EvaluateCoordinatorCloseoutGrounding failed", err)
	if strings.TrimSpace(verdict.Code) != "" || verdict.CitationsRequired {
		t.Fatalf("verdict=%+v want traced pass without citations_required", verdict)
	}
	if verdict.Grounding == nil || !verdict.Grounding.Traced || len(verdict.Grounding.CitedEvidence) != 1 || verdict.Grounding.CitedEvidence[0].Handle != "tui#1" {
		t.Fatalf("grounding=%+v want traced tui#1", verdict.Grounding)
	}
}

func TestCitationsRequiredRendersObservedHandlesWhenPathsAreEmpty(t *testing.T) {
	t.Parallel()
	rejectFmt := coordinatorRejectFmt(t)
	for _, code := range []string{policycode.InvestCitationsRequired.String(), policycode.SynthCitationsRequired.String()} {
		surface := "implement_investigate"
		if code == policycode.SynthCitationsRequired.String() {
			surface = "implement_synthesis"
		}
		out, err := rejectFmt.Format(t.Context(), code, map[string]any{
			"surface":                 surface,
			"reject_observation":      "citations_required",
			"observed_handles_sample": "command#1, terminal_session#2",
			"observed_paths_count":    0,
			"observed_paths_omitted":  0,
			"observed_paths_sample":   "",
			"observed_urls_count":     0,
			"observed_urls_sample":    "",
		})
		testutil.FailErr(t, "Format("+code+")", err)
		if !strings.Contains(out, "Observed sample: command#1, terminal_session#2") {
			t.Fatalf("%s rendered without observed_handles_sample:\n%s", code, out)
		}
	}
}
