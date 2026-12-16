package guidance

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/config"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestComposeToolResultCompleted(t *testing.T) {
	tr := ComposeToolResult("package main\n", ToolResultFacts{}, nil)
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

// Quiet chrome follows the registry row for the raised code; the body never
// enters the decision.
func TestComposeToolResultUiVisibilityFollowsRegistry(t *testing.T) {
	bundled, err := LoadHintConfig(extpacks.Bundled(config.PlatformPolicy))
	testutil.FailErr(t, "LoadHintConfig failed", err)
	stock, err := LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfigStock failed", err)

	for name, tc := range map[string]struct {
		hints   *HintConfig
		facts   ToolResultFacts
		outcome api.ToolResultOutcome
		vis     api.ToolResultUiVisibility
	}{
		"coordinator read reject is benign": {
			hints:   bundled,
			facts:   ToolResultFacts{Outcome: api.ToolResultOutcomeRejected, Codes: []string{"COORDINATOR_READ_OUTSIDE_SCOPE"}},
			outcome: api.ToolResultOutcomeRejected,
			vis:     api.ToolResultUiVisibilityBenign,
		},
		"progress missing is benign": {
			hints:   stock,
			facts:   ToolResultFacts{Outcome: api.ToolResultOutcomeRejected, Codes: []string{"PROGRESS_MISSING"}},
			outcome: api.ToolResultOutcomeRejected,
			vis:     api.ToolResultUiVisibilityBenign,
		},
		"code with no registry row is benign": {
			hints:   nil,
			facts:   ToolResultFacts{Outcome: api.ToolResultOutcomeRejected, Codes: []string{"PROGRESS_MISSING"}},
			outcome: api.ToolResultOutcomeRejected,
			vis:     api.ToolResultUiVisibilityBenign,
		},
		"refusal with no code stays visible": {
			hints:   nil,
			facts:   ToolResultFacts{Outcome: api.ToolResultOutcomeRejected},
			outcome: api.ToolResultOutcomeRejected,
			vis:     api.ToolResultUiVisibilityNormal,
		},
		"spec posture reject is normal": {
			hints:   stock,
			facts:   ToolResultFacts{Outcome: api.ToolResultOutcomeRejected, Codes: []string{"SPEC_POSTURE_STUB_REQUIRED"}},
			outcome: api.ToolResultOutcomeRejected,
			vis:     api.ToolResultUiVisibilityNormal,
		},
		"phase exit required is visible": {
			hints:   bundled,
			facts:   ToolResultFacts{Codes: []string{"WORKFLOW_PHASE_EXIT_REQUIRED"}},
			outcome: api.ToolResultOutcomeCompleted,
			vis:     api.ToolResultUiVisibilityNormal,
		},
	} {
		t.Run(name, func(t *testing.T) {
			tr := ComposeToolResult("body", tc.facts, tc.hints)
			if tr == nil {
				t.Fatal("expected tool result")
			}
			if tr.Outcome != tc.outcome {
				t.Fatalf("outcome = %q want %q", tr.Outcome, tc.outcome)
			}
			if tr.UiVisibility != tc.vis {
				t.Fatalf("ui_visibility = %q want %q", tr.UiVisibility, tc.vis)
			}
		})
	}
}

// Every raised code reaches the wire in raise order.
// v1.0.2 (b6120abc3035) repomap and survey/directory_map produced these
// diagnostics. A stored result can carry a host-stamped code independently
// of the opaque content that survives recovery of an invocation body.
func TestCompletedMapReplayPreservesEvidence(t *testing.T) {
	hints, err := LoadHintConfigStock()
	testutil.FailErr(t, "load stock policies", err)
	for code, wire := range map[string]string{
		"REPO_MAP_EMPTY":    `{"tool":"list_dir","content":"{\"view\":\"tags\",\"source_files\":2,\"tags\":[],\"diagnostics\":{\"hint_code\":\"REPO_MAP_EMPTY\"}}","outcome":"completed","codes":["REPO_MAP_EMPTY"],"ui_visibility":"benign"}`,
		"REPO_MAP_NO_FILES": `{"tool":"list_dir","content":"{\"view\":\"map\",\"files_scanned\":0,\"source_files\":0,\"diagnostics\":{\"hint_code\":\"REPO_MAP_NO_FILES\"}}","outcome":"completed","codes":["REPO_MAP_NO_FILES"],"ui_visibility":"benign"}`,
	} {
		if _, active := hints.HintCodes[code]; active {
			t.Fatalf("retired diagnostic %s still advertises a live policy", code)
		}
		var saved api.ToolResult
		testutil.FailErr(t, "decode released tool result", json.Unmarshal([]byte(wire), &saved))
		if saved.Tool != "list_dir" || saved.Content == "" || saved.PrimaryCode() != code || saved.Outcome != api.ToolResultOutcomeCompleted || saved.UiVisibility != api.ToolResultUiVisibilityBenign {
			t.Fatalf("lost saved observation %s: %+v", code, saved)
		}
		tr := ComposeToolResult(saved.Content, ToolResultFacts{Codes: saved.Codes}, hints)
		if tr == nil || tr.Content != saved.Content || tr.Outcome != saved.Outcome || tr.UiVisibility != saved.UiVisibility || len(tr.Codes) != 1 || tr.PrimaryCode() != code || len(tr.Feedback) != 1 || tr.Feedback[0].Code != code {
			t.Fatalf("replayed %s as %+v", code, tr)
		}
		bodyOnly := ComposeToolResult(saved.Content, ToolResultFacts{Outcome: saved.Outcome}, nil)
		if bodyOnly == nil || bodyOnly.Content != saved.Content || bodyOnly.Outcome != saved.Outcome || bodyOnly.UiVisibility != api.ToolResultUiVisibilityNormal || len(bodyOnly.Codes) != 0 || len(bodyOnly.Feedback) != 0 {
			t.Fatalf("promoted body diagnostic %s into host feedback: %+v", code, bodyOnly)
		}
	}
}

func TestHistoricalRefusalsRetainRecordedEvidence(t *testing.T) {
	hints, err := LoadHintConfigStock()
	testutil.FailErr(t, "load stock policies", err)
	// Preserve distinct observations for repeated historical refusals in order.
	// Stable tags supply the full guard inventory in
	// releasecontract.TestStableTagsPreservePublicHints.
	for tool, code := range map[string]string{
		"fetch_url": "FETCH_URL_DEST_DENIED",
		"grep":      "GREP_REGEX_INVALID",
		"read":      "SOURCE_PARSE_INCOMPLETE",
	} {
		t.Run(tool, func(t *testing.T) {
			facts := ToolResultFacts{Outcome: api.ToolResultOutcomeRejected}.
				WithFeedback(code, map[string]any{"operation": tool, "path": "a"}, nil).
				WithFeedback(code, map[string]any{"operation": tool, "path": "b"}, nil)
			result := ComposeToolResult("Code: "+code, facts, hints)
			if result == nil || result.Outcome != facts.Outcome || result.PrimaryCode() != code || len(result.Codes) != 1 || len(result.Feedback) != 2 ||
				!reflect.DeepEqual(result.Codes, facts.Codes) || !reflect.DeepEqual(result.Feedback, facts.Feedback) {
				t.Fatalf("replay changed refusal: %+v", result)
			}
		})
	}
}

func TestComposeToolResultCarriesEveryRaisedCode(t *testing.T) {
	facts := ToolResultFacts{}.
		WithCode("BANNER_TASK_QUEUED").
		WithCode("BANNER_WORKER_INFLIGHT_ROSTER")
	tr := ComposeToolResult("body", facts, nil)
	if len(tr.Codes) != 2 {
		t.Fatalf("codes = %v want both raised codes", tr.Codes)
	}
	if tr.Codes[0] != "BANNER_TASK_QUEUED" || tr.Codes[1] != "BANNER_WORKER_INFLIGHT_ROSTER" {
		t.Fatalf("codes = %v want raise order preserved", tr.Codes)
	}
	if tr.PrimaryCode() != "BANNER_TASK_QUEUED" {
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
			tr := ComposeToolResult(body, ToolResultFacts{}, nil)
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
	}, nil)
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

func TestApplyDelegateDispatchMetadata(t *testing.T) {
	tr := &api.ToolResult{Content: "Worker dispatched"}
	ApplyTaskDispatchMetadata("delegate_dispatch", tr, &api.WorkerDispatch{WorkerID: "job-dd", LegID: "leg-1"})
	if tr.Dispatch == nil || tr.Dispatch.WorkerID != "job-dd" {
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
	tr := ComposeToolResult(body, ToolResultFacts{}, nil)
	ApplyTaskDispatchMetadata("task", tr, nil)
	if tr.Dispatch != nil {
		t.Fatalf("dispatch inferred from the body: %+v", tr.Dispatch)
	}
}

func TestApplyTaskDispatchMetadataIgnoresNonDispatchTools(t *testing.T) {
	for _, tool := range []string{"read", "grep", "write"} {
		tr := ComposeToolResult("result", ToolResultFacts{}, nil)
		ApplyTaskDispatchMetadata(tool, tr, &api.WorkerDispatch{WorkerID: "job-abc"})
		if tr.Dispatch != nil {
			t.Fatalf("%s took a dispatch: %+v", tool, tr.Dispatch)
		}
	}
}

// A refusal's outcome and code come from its facts with the stock hint
// registry, whatever its body says.
func TestRefusalComposesRejectedWithItsCode(t *testing.T) {
	hints, err := LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	for _, code := range []string{"DISALLOWED_AGENT", "COORDINATOR_READ_OUTSIDE_SCOPE", "SPEC_POSTURE_STUB_REQUIRED"} {
		refusal := NewRefusal(code, "refusal body")
		tr := ComposeToolResult(refusal.Body, refusal.Facts, hints)
		if tr == nil {
			t.Fatalf("%s: no tool result", code)
		}
		if tr.Outcome != api.ToolResultOutcomeRejected || len(tr.Codes) != 1 || tr.PrimaryCode() != code {
			t.Fatalf("%s: outcome = %q codes = %v", code, tr.Outcome, tr.Codes)
		}
	}
}
