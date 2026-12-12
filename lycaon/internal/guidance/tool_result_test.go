package guidance

import (
	"testing"

	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestComposeToolResultCompleted(t *testing.T) {
	tr := ComposeToolResult("package main\n", ToolResultFacts{})
	if tr == nil {
		t.Fatal("expected tool result")
	}
	if tr.Outcome != api.ToolResultOutcomeCompleted {
		t.Fatalf("outcome = %q want completed", tr.Outcome)
	}
	if tr.UiVisibility != api.ToolResultUiVisibilityNormal {
		t.Fatalf("ui_visibility = %q want normal", tr.UiVisibility)
	}
	if len(tr.Codes) != 0 {
		t.Fatalf("codes = %v want none", tr.Codes)
	}
}

// Every raised code reaches the wire in raise order.
func TestComposeToolResultCarriesEveryRaisedCode(t *testing.T) {
	facts := ToolResultFacts{}.
		WithCode(policycode.WebSearchDuplicateQuery).
		WithCode(policycode.OverlayPromoteSpill)
	tr := ComposeToolResult("body", facts)
	if len(tr.Codes) != 2 {
		t.Fatalf("codes = %v want both raised codes", tr.Codes)
	}
	if tr.Codes[0] != policycode.WebSearchDuplicateQuery.String() || tr.Codes[1] != policycode.OverlayPromoteSpill.String() {
		t.Fatalf("codes = %v want raise order preserved", tr.Codes)
	}
	if tr.PrimaryCode() != policycode.WebSearchDuplicateQuery.String() {
		t.Fatalf("primary = %q want the first raised", tr.PrimaryCode())
	}
}

// TestComposeToolResultIgnoresRefusalProseInTheBody keeps outcome authority in facts.
func TestComposeToolResultIgnoresRefusalProseInTheBody(t *testing.T) {
	for name, body := range map[string]string{
		"file documenting the errno family": `{"path":"docs/security.md","content":"63\tOne EACCES reaches the host as permission denied, PermissionDenied, EACCES, or Access is denied depending on the runtime."}`,
		"file naming the permission system": `{"path":"AGENTS.md","content":"1\tDetection packs may raise additional approval asks on top of the permission system."}`,
		"fetched page with a kiss code":     "[https://www.rfc-editor.org/rfc/rfc5905.txt] lines 1980-1982\n1981|   | 4 access denied          | The access controls have blacklisted",
		"command output quoting a denial":   `{"tail":"grep: permission denied\n","ok":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			tr := ComposeToolResult(body, ToolResultFacts{})
			if tr == nil {
				t.Fatal("expected tool result")
			}
			if tr.Outcome != api.ToolResultOutcomeCompleted {
				t.Fatalf("outcome = %q want completed — the body is data, not evidence about this call", tr.Outcome)
			}
		})
	}
}

// The producer's statement is what lands, including for a call that failed.
func TestComposeToolResultCarriesStatedFailure(t *testing.T) {
	tr := ComposeToolResult("touch: /root/x: permission denied", ToolResultFacts{
		Outcome: api.ToolResultOutcomeError,
	})
	if tr.Outcome != api.ToolResultOutcomeError {
		t.Fatalf("outcome = %q want error", tr.Outcome)
	}
}

func TestApplyTaskDispatchMetadata(t *testing.T) {
	tr := &api.ToolResult{Content: "Worker queued"}
	dispatch := &api.WorkerDispatch{WorkerID: "job-abc", ChildSessionID: "child-abc"}
	ApplyTaskDispatchMetadata("task", tr, dispatch)
	if tr.Tool != "task" {
		t.Fatalf("tool = %q want task", tr.Tool)
	}
	if tr.Dispatch == nil || tr.Dispatch.WorkerID != "job-abc" || tr.Dispatch.ChildSessionID != "child-abc" {
		t.Fatalf("dispatch = %+v", tr.Dispatch)
	}
	if tr.UiVisibility != api.ToolResultUiVisibilityNormal {
		t.Fatalf("ui_visibility = %q want normal", tr.UiVisibility)
	}
}

// An instruction that started a round carries the round's dispatch, so the
// round's completion has a row to land on.
func TestApplyInstructWorkerDispatchMetadata(t *testing.T) {
	tr := &api.ToolResult{Content: `{"worker":"fixer","outcome":"started"}`}
	ApplyTaskDispatchMetadata("instruct_worker", tr, &api.WorkerDispatch{WorkerID: "round-2"})
	if tr.Tool != "instruct_worker" || tr.Dispatch == nil || tr.Dispatch.WorkerID != "round-2" {
		t.Fatalf("result = %+v", tr)
	}
	other := &api.ToolResult{}
	ApplyTaskDispatchMetadata("shelve_overlay", other, &api.WorkerDispatch{WorkerID: "x"})
	if other.Dispatch != nil {
		t.Fatalf("a tool that starts no round took a dispatch: %+v", other)
	}
}

// Dispatch comes only from the producer's fact, never from a body shaped like
// a dispatch envelope.
func TestApplyTaskDispatchMetadataIgnoresMissingDispatch(t *testing.T) {
	body := `{"agent_type":"implementer","job_id":"550e8400-e29b-41d4-a716-446655440000","status":"enqueued"}
Code: BANNER_TASK_QUEUED`
	tr := ComposeToolResult(body, ToolResultFacts{})
	ApplyTaskDispatchMetadata("task", tr, nil)
	if tr.Dispatch != nil {
		t.Fatalf("dispatch inferred from the body: %+v", tr.Dispatch)
	}
}

func TestApplyTaskDispatchMetadataIgnoresNonDispatchTools(t *testing.T) {
	for _, tool := range []string{"read", "grep", "write"} {
		tr := ComposeToolResult("result", ToolResultFacts{})
		ApplyTaskDispatchMetadata(tool, tr, &api.WorkerDispatch{WorkerID: "job-abc"})
		if tr.Dispatch != nil {
			t.Fatalf("%s took a dispatch: %+v", tool, tr.Dispatch)
		}
	}
}

// A refusal's outcome and code come from its facts, whatever its body says.
func TestRefusalComposesRejectedWithItsCode(t *testing.T) {
	entries, err := hintregistry.ListEffective()
	testutil.FailErr(t, "load registry", err)
	for _, entry := range entries {
		code, ok := registered.Lookup(entry.Code)
		if !ok {
			t.Fatalf("%s: registry row does not resolve", entry.Code)
		}
		refusal := NewRefusal(code, "refusal body")
		tr := ComposeToolResult(refusal.Body, refusal.Facts)
		if tr == nil {
			t.Fatalf("%s: no tool result", entry.Code)
		}
		if tr.Outcome != api.ToolResultOutcomeRejected || len(tr.Codes) != 1 || tr.PrimaryCode() != entry.Code {
			t.Fatalf("%s: outcome = %q codes = %v", entry.Code, tr.Outcome, tr.Codes)
		}
	}
}

// A result takes the visibility its code declares: a registry row's category,
// severity and emit channel, or an approval outcome's catalog row. A result
// with no code is ordinary.
func TestComposeToolResultTakesDeclaredVisibility(t *testing.T) {
	entries, err := hintregistry.ListEffective()
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	for _, entry := range entries {
		code, ok := registered.Lookup(entry.Code)
		if !ok {
			t.Errorf("%s: registry row does not resolve", entry.Code)
			continue
		}
		if got, want := ComposeToolResult("body", ToolResultFacts{}.WithCode(code)).UiVisibility, entry.Properties.UIVisibility; got != want {
			t.Errorf("%s: ui_visibility = %q, row declares %q", entry.Code, got, want)
		}
	}
	outcomes, err := approvaloutcome.Load()
	if err != nil {
		t.Fatalf("load approval outcomes: %v", err)
	}
	for id, entry := range outcomes.Outcomes {
		code, ok := policycode.Resolve(id)
		if !ok {
			t.Errorf("%s: approval outcome has no generated code", id)
			continue
		}
		if got := ComposeToolResult("body", ToolResultFacts{}.WithCode(code)).UiVisibility; got != entry.UIVisibility {
			t.Errorf("%s: ui_visibility = %q, catalog declares %q", id, got, entry.UIVisibility)
		}
	}
	if got := ComposeToolResult("body", ToolResultFacts{}).UiVisibility; got != api.ToolResultUiVisibilityNormal {
		t.Errorf("no code: ui_visibility = %q, want normal", got)
	}
}
