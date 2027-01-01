package actioncard

import (
	"encoding/xml"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/workercompletionxml"
	"github.com/lycaon/lycaon/pkg/api"
)

const taskCatalogLabelFixture = "Start worker"

func makeWorkerEnvelope(agentType string, status api.WorkerSummaryStatus, summary string) string {
	out, _ := xml.MarshalIndent(workercompletionxml.Doc{
		Worker:    "fixer",
		AgentType: agentType,
		State:     string(status),
		Summary:   workercompletionxml.Text(summary),
	}, "", "  ")
	return strings.ReplaceAll(string(out), "&#xA;", "\n")
}

func assertNoTookOrReceipt(t *testing.T, d *api.ActionDescriptor) {
	t.Helper()
	if _, ok := fact(d.Facts, api.ActionFactTook); ok {
		t.Fatalf("worker card should not carry took fact: %+v", d.Facts)
	}
	if _, ok := fact(d.Facts, api.ActionFactChanged); ok {
		t.Fatalf("worker card should not carry changed fact: %+v", d.Facts)
	}
	for _, link := range d.Links {
		if link.Kind == linkReceipt {
			t.Fatalf("worker card should not carry receipt link: %+v", d.Links)
		}
	}
}

func TestTaskPresenterBeforeAndAfterCompletionEveryStatus(t *testing.T) {
	settled := time.Unix(200, 0)
	baseResult := api.ToolResult{
		Tool:       "task",
		ToolCallID: "call-1",
		ToolArgs: map[string]any{
			"name":       "fixer",
			"agent_type": "implementer",
			"brief":      map[string]any{"goal": "Fix the broken parser"},
		},
		Content:    `{"job_id":"job-1","status":"enqueued"}`,
		Dispatch:   &api.WorkerDispatch{WorkerID: "job-1", ChildSessionID: "child-1", AgentType: "implementer"},
		Invocation: &api.InvocationReceipt{Status: api.InvocationStatusCompleted, StartedAt: time.Unix(100, 0), SettledAt: &settled},
	}

	// Before completion: worker fact is started, no preview, no generic completed.
	before := ForResult(ResultInput{Result: baseResult, CallOrigin: api.MessageOriginModel, Label: taskCatalogLabelFixture})
	if before == nil {
		t.Fatal("expected descriptor for task")
	}
	checkBounded(t, *before)
	assertNoTookOrReceipt(t, before)
	if before.Label != "Start worker" || before.RowTarget != "fixer" || before.Status != statusDone {
		t.Fatalf("before header = (%q, %q, %q)", before.Label, before.RowTarget, before.Status)
	}
	if before.Ran.Text != "Fix the broken parser" || before.Ran.Noun != "brief" {
		t.Fatalf("before ran = %+v", before.Ran)
	}
	if before.Preview != nil {
		t.Fatalf("before completion should have no preview: %+v", before.Preview)
	}
	if !reflect.DeepEqual(before.Facts, []api.ActionFact{{Kind: api.ActionFactWorker, Role: "implementer", State: "started"}}) {
		t.Fatalf("before facts = %+v", before.Facts)
	}
	if !reflect.DeepEqual(before.Row, []api.ActionFactKind{api.ActionFactWorker}) {
		t.Fatalf("before row = %v", before.Row)
	}

	// After completion: test every WorkerSummaryStatus value.
	for _, status := range api.AllWorkerSummaryStatusValues() {
		t.Run(string(status), func(t *testing.T) {
			longLine := strings.Repeat("x", maxPreviewLineGraphemes+30)
			summaryText := strings.Join([]string{
				"Line one summary",
				longLine,
				"Line three",
				"Line four",
				"Line five omitted",
				"Line six omitted",
			}, "\n")
			env := makeWorkerEnvelope("implementer", status, summaryText)
			ws := &api.WorkerSummaryMeta{
				WorkerID:       "job-1",
				ChildSessionID: "child-1",
				WorkerName:     "fixer",
				AgentType:      "implementer",
				Status:         status,
				Envelope:       env,
			}
			after := ForResult(ResultInput{
				Result:        baseResult,
				WorkerSummary: ws,
				CallOrigin:    api.MessageOriginModel,
				Label:         taskCatalogLabelFixture,
			})
			if after == nil {
				t.Fatal("expected descriptor after completion")
			}
			checkBounded(t, *after)
			assertNoTookOrReceipt(t, after)
			wantStatus := statusDone
			if status == api.WorkerSummaryStatusFailed {
				wantStatus = statusError
			}
			if after.Label != "Start worker" || after.RowTarget != "fixer" || after.Status != wantStatus {
				t.Fatalf("after header = (%q, %q, %q), want status %q", after.Label, after.RowTarget, after.Status, wantStatus)
			}
			if !reflect.DeepEqual(after.Facts, []api.ActionFact{{Kind: api.ActionFactWorker, Role: "implementer", State: string(status)}}) {
				t.Fatalf("after facts = %+v", after.Facts)
			}
			if !reflect.DeepEqual(after.Row, []api.ActionFactKind{api.ActionFactWorker}) {
				t.Fatalf("after row = %v", after.Row)
			}
			if after.Preview == nil || after.Preview.Kind != "output" || len(after.Preview.Lines) != maxPreviewLines || after.Preview.LinesOmitted != 2 {
				t.Fatalf("after preview = %+v", after.Preview)
			}
			if gotRunes := len([]rune(after.Preview.Lines[1].Text)); gotRunes != maxPreviewLineGraphemes || len(after.Preview.Lines[1].Text) > maxPreviewLineBytes {
				t.Fatalf("preview line bound = %d runes / %d bytes (%q)", gotRunes, len(after.Preview.Lines[1].Text), after.Preview.Lines[1].Text)
			}
		})
	}
}

func TestHostOriginPairLabelAndWorkerName(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    api.WorkerSummaryStatus
		wantLabel string
	}{
		{"finished", api.WorkerSummaryStatusComplete, "Worker finished"},
		{"failed", api.WorkerSummaryStatusFailed, "Worker finished"},
		{"held", api.WorkerSummaryStatusHeld, "Worker paused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := makeWorkerEnvelope("reviewer", tc.status, "Host pair summary")
			ws := &api.WorkerSummaryMeta{
				WorkerID:       "job-h",
				ChildSessionID: "child-h",
				WorkerName:     "auditor",
				AgentType:      "reviewer",
				Status:         tc.status,
				Envelope:       env,
			}
			d := ForResult(ResultInput{
				Result: api.ToolResult{
					Tool:       "task",
					ToolCallID: "task:job-h",
					ToolArgs:   map[string]any{"job_id": "job-h", "agent_type": "reviewer"},
					Content:    env,
					Dispatch:   &api.WorkerDispatch{WorkerID: "job-h", ChildSessionID: "child-h", AgentType: "reviewer"},
				},
				WorkerSummary: ws,
				CallOrigin:    api.MessageOriginHost,
			})
			if d == nil {
				t.Fatal("expected descriptor for host pair")
			}
			checkBounded(t, *d)
			assertNoTookOrReceipt(t, d)
			if d.Label != tc.wantLabel || d.RowTarget != "auditor" {
				t.Fatalf("host pair = (%q, %q), want (%q, %q)", d.Label, d.RowTarget, tc.wantLabel, "auditor")
			}
			if d.Ran.Text != "auditor" || d.Ran.Noun != "target" {
				t.Fatalf("host pair ran = %+v", d.Ran)
			}
			if !reflect.DeepEqual(d.Facts, []api.ActionFact{{Kind: api.ActionFactWorker, Role: "reviewer", State: string(tc.status)}}) {
				t.Fatalf("host pair facts = %+v", d.Facts)
			}
			if d.Preview == nil || len(d.Preview.Lines) != 1 || d.Preview.Lines[0].Text != "Host pair summary" {
				t.Fatalf("host pair preview = %+v", d.Preview)
			}
		})
	}
}

func TestDelegateDispatchUsesStartWorkerLabel(t *testing.T) {
	d := ForResult(ResultInput{
		Result: api.ToolResult{
			Tool:       "delegate_dispatch",
			ToolCallID: "call-legacy",
			ToolArgs:   map[string]any{"name": "legacy-worker", "agent_type": "implementer", "description": "Migrate tests"},
			Dispatch:   &api.WorkerDispatch{WorkerID: "job-legacy", ChildSessionID: "child-legacy", AgentType: "implementer"},
		},
		CallOrigin: api.MessageOriginModel,
		Label:      taskCatalogLabelFixture,
	})
	if d == nil {
		t.Fatal("expected descriptor for delegate_dispatch")
	}
	checkBounded(t, *d)
	assertNoTookOrReceipt(t, d)
	if d.Label != "Start worker" || d.RowTarget != "legacy-worker" || d.Ran.Text != "Migrate tests" || d.Ran.Noun != "brief" {
		t.Fatalf("delegate_dispatch = %+v", d)
	}
	if !reflect.DeepEqual(d.Facts, []api.ActionFact{{Kind: api.ActionFactWorker, Role: "implementer", State: "started"}}) {
		t.Fatalf("delegate_dispatch facts = %+v", d.Facts)
	}
}

func TestInstructWorkerStartedAndQueued(t *testing.T) {
	baseArgs := map[string]any{"worker": "fixer", "instructions": "Add edge-case tests\nCover empty input"}

	// Started round before completion.
	started := ForResult(ResultInput{
		Result: api.ToolResult{
			Tool:     "instruct_worker",
			ToolArgs: baseArgs,
			Dispatch: &api.WorkerDispatch{WorkerID: "round-2", ChildSessionID: "child-1", AgentType: "implementer"},
		},
	})
	checkBounded(t, *started)
	assertNoTookOrReceipt(t, started)
	if started.Label != "Instruct worker" || started.RowTarget != "fixer" || started.Ran.Text != "Add edge-case tests\nCover empty input" || started.Ran.Noun != "message" {
		t.Fatalf("instruct started = %+v", started)
	}
	if !reflect.DeepEqual(started.Facts, []api.ActionFact{{Kind: api.ActionFactWorker, Role: "implementer", State: "started"}}) || started.Preview != nil {
		t.Fatalf("instruct started facts/preview = %+v / %+v", started.Facts, started.Preview)
	}

	// Started round after completion rewrite.
	env := makeWorkerEnvelope("implementer", api.WorkerSummaryStatusComplete, "Added edge-case tests")
	completed := ForResult(ResultInput{
		Result: api.ToolResult{
			Tool:     "instruct_worker",
			ToolArgs: baseArgs,
			Dispatch: &api.WorkerDispatch{WorkerID: "round-2", ChildSessionID: "child-1", AgentType: "implementer"},
		},
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID: "round-2", ChildSessionID: "child-1", WorkerName: "fixer", AgentType: "implementer",
			Status: api.WorkerSummaryStatusComplete, Envelope: env,
		},
	})
	checkBounded(t, *completed)
	if !reflect.DeepEqual(completed.Facts, []api.ActionFact{{Kind: api.ActionFactWorker, Role: "implementer", State: "complete"}}) {
		t.Fatalf("instruct completed facts = %+v", completed.Facts)
	}
	if completed.Preview == nil || len(completed.Preview.Lines) != 1 || completed.Preview.Lines[0].Text != "Added edge-case tests" {
		t.Fatalf("instruct completed preview = %+v", completed.Preview)
	}

	// Queued instructions keep their stated send outcome permanently.
	for _, state := range []string{"queued"} {
		t.Run(state, func(t *testing.T) {
			d := ForResult(ResultInput{
				Result: api.ToolResult{
					Tool:      "instruct_worker",
					ToolArgs:  baseArgs,
					CardFacts: []api.ActionFact{{Kind: api.ActionFactWorker, Role: "implementer", State: state}},
				},
			})
			checkBounded(t, *d)
			assertNoTookOrReceipt(t, d)
			if !reflect.DeepEqual(d.Facts, []api.ActionFact{{Kind: api.ActionFactWorker, Role: "implementer", State: state}}) {
				t.Fatalf("%s facts = %+v", state, d.Facts)
			}
			if !reflect.DeepEqual(d.Row, []api.ActionFactKind{api.ActionFactWorker}) || d.Preview != nil {
				t.Fatalf("%s row/preview = %v / %+v", state, d.Row, d.Preview)
			}
		})
	}
}

func TestWorkerCancelGracefulAndFinal(t *testing.T) {
	graceful := ForResult(ResultInput{
		Result: api.ToolResult{
			Tool:      "worker_cancel",
			ToolArgs:  map[string]any{"worker": "fixer", "reason": "Switching approach"},
			CardFacts: []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "cancellation_requested"}},
		},
	})
	checkBounded(t, *graceful)
	assertNoTookOrReceipt(t, graceful)
	if graceful.Label != "Cancel worker" || graceful.RowTarget != "fixer" || graceful.Ran.Text != "Switching approach" || graceful.Ran.Noun != "message" {
		t.Fatalf("graceful cancel = %+v", graceful)
	}
	if !reflect.DeepEqual(graceful.Facts, []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "cancellation_requested"}}) {
		t.Fatalf("graceful cancel facts = %+v", graceful.Facts)
	}
	if !reflect.DeepEqual(graceful.Row, []api.ActionFactKind{api.ActionFactResult}) || graceful.Preview != nil {
		t.Fatalf("graceful cancel row/preview = %v / %+v", graceful.Row, graceful.Preview)
	}

	final := ForResult(ResultInput{
		Result: api.ToolResult{
			Tool:      "worker_cancel",
			ToolArgs:  map[string]any{"worker": "fixer"},
			CardFacts: []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "canceled"}},
		},
	})
	checkBounded(t, *final)
	assertNoTookOrReceipt(t, final)
	if final.RowTarget != "fixer" || final.Ran.Text != "fixer" || final.Ran.Noun != "target" {
		t.Fatalf("final cancel without reason = %+v", final)
	}
	if !reflect.DeepEqual(final.Facts, []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "canceled"}}) {
		t.Fatalf("final cancel facts = %+v", final.Facts)
	}
}

func TestAnswerDecisionAndRefusedWorkerCalls(t *testing.T) {
	answered := ForResult(ResultInput{
		Result: api.ToolResult{
			Tool:     "answer_decision",
			ToolArgs: map[string]any{"worker": "asker", "answer": "Use UTF-8"},
		},
	})
	checkBounded(t, *answered)
	assertNoTookOrReceipt(t, answered)
	if answered.Label != "Answer decision" || answered.RowTarget != "asker" || answered.Ran.Text != "Use UTF-8" || answered.Ran.Noun != "message" {
		t.Fatalf("answer_decision = %+v", answered)
	}
	if !reflect.DeepEqual(answered.Facts, []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "answered"}}) {
		t.Fatalf("answer_decision facts = %+v", answered.Facts)
	}

	// Refused dispatch and refused worker calls show refusal + stop code, never started/answered/canceled.
	for _, tc := range []struct {
		tool string
		args map[string]any
		code string
	}{
		{"task", map[string]any{"name": "fixer", "brief": map[string]any{"goal": "Edit files"}}, "WORKER_DISPATCH_REFUSED"},
		{"instruct_worker", map[string]any{"worker": "fixer", "instructions": "Retry"}, "INSTRUCT_WORKER_ASKING"},
		{"worker_cancel", map[string]any{"worker": "fixer", "reason": "Stop"}, "WORKER_CANCEL_NOT_RUNNING"},
		{"answer_decision", map[string]any{"worker": "asker", "answer": "Yes"}, "DECISION_NOT_FOUND"},
	} {
		t.Run("refused_"+tc.tool, func(t *testing.T) {
			in := ResultInput{
				Result: api.ToolResult{
					Tool:     tc.tool,
					ToolArgs: tc.args,
					Outcome:  api.ToolResultOutcomeRejected,
					Codes:    []string{tc.code},
				},
			}
			if tc.tool == "task" {
				in.Label = taskCatalogLabelFixture
			}
			d := ForResult(in)
			checkBounded(t, *d)
			assertNoTookOrReceipt(t, d)
			if d.Status != statusError {
				t.Fatalf("status = %q, want error", d.Status)
			}
			wantFacts := []api.ActionFact{
				{Kind: api.ActionFactResult, Outcome: "refused"},
				{Kind: api.ActionFactStoppedBy, By: "host_stop", Code: tc.code},
			}
			if !reflect.DeepEqual(d.Facts, wantFacts) {
				t.Fatalf("refused facts = %+v, want %+v", d.Facts, wantFacts)
			}
			if !reflect.DeepEqual(d.Row, []api.ActionFactKind{api.ActionFactResult}) || d.Preview != nil {
				t.Fatalf("refused row/preview = %v / %+v", d.Row, d.Preview)
			}
		})
	}
}

// The card's preview holds the worker's words; what the host says about the
// report stands apart from them.
func TestWorkerCardKeepsTheHostsNoteApart(t *testing.T) {
	for _, tool := range []string{"task", "instruct_worker"} {
		for _, doc := range []workercompletionxml.Doc{
			{Summary: "by-worker"},
			{Summary: "by-worker", PolicyNotice: "by-host"},
			{PolicyNotice: "by-host"},
			{},
		} {
			doc.Worker, doc.AgentType, doc.State = "fixer", "implementer", string(api.WorkerSummaryStatusPartial)
			envelope, err := xml.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			card := ForResult(ResultInput{
				Result:        api.ToolResult{Tool: tool, ToolCallID: "call-1", Dispatch: &api.WorkerDispatch{WorkerID: "job-1", AgentType: "implementer"}},
				WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-1", AgentType: "implementer", Status: api.WorkerSummaryStatusPartial, Envelope: string(envelope)},
				CallOrigin:    api.MessageOriginModel, Label: taskCatalogLabelFixture,
			})
			var preview string
			if card.Preview != nil {
				preview = card.Preview.Lines[0].Text
			}
			if preview != string(doc.Summary) || card.HostNote != string(doc.PolicyNotice) {
				t.Errorf("%s %+v: preview %q, note %q", tool, doc, preview, card.HostNote)
			}
		}
	}
}
