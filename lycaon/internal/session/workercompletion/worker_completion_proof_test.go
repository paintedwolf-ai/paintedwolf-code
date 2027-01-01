package workercompletion_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/surveyreceipt"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBuildWorkerCompletionProofIncludesReceiptsAndDigest(t *testing.T) {
	receiptOut := surveyreceipt.Attach(`[{"path":"a.go"}]`, surveyreceipt.New("grep", ".", 1, 32, false))
	msgs := []api.Message{
		{
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: "tc1", Name: "grep", Args: map[string]any{"pattern": "foo"}}},
		},
		{Role: api.MessageRoleTool, Content: receiptOut},
	}
	proof := workercompletion.BuildWorkerCompletionProof(t.Context(), msgs, workercompletion.SourceRevision{})
	if proof.ReceiptCount != 1 || len(proof.SurveyTools) != 1 {
		t.Fatalf("proof = %+v", proof)
	}
	digest := workercompletion.FormatWorkerDigest("path-explorer", "job-1", "complete", "survey done", proof, workercompletion.WorkerCompletionReport{})
	if !strings.Contains(digest, "Survey receipts: 1") {
		t.Fatalf("digest = %q", digest)
	}
}

func TestCollectPresentableVisualArtifactIDsSkipsLiveRecording(t *testing.T) {
	msgs := []api.Message{
		{
			Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{
				Outcome: api.ToolResultOutcomeCompleted,
				Visual:  &api.VisualArtifact{ID: "still-1", Mime: "image/png", Source: api.VisualArtifactSourceCapture},
			},
			Content: `{"artifact_id":"still-1"}`,
		},
		{
			Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{
				Outcome: api.ToolResultOutcomeCompleted,
				Visual:  &api.VisualArtifact{ID: "live-1", Mime: "video/mp4", Source: api.VisualArtifactSourceCapture, PageID: "page-1"},
			},
			Content: `{"artifact_id":"live-1"}`,
		},
		{
			Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{
				Outcome: api.ToolResultOutcomeCompleted,
				Visual:  &api.VisualArtifact{ID: "render-1", Mime: "image/png", Source: api.VisualArtifactSourceRender},
			},
			Content: `{"artifact_id":"render-1"}`,
		},
	}
	ids := workercompletion.CollectPresentableVisualArtifactIDs(msgs)
	if len(ids) != 2 || ids[0] != "still-1" || ids[1] != "render-1" {
		t.Fatalf("ids = %#v", ids)
	}
	proof := workercompletion.BuildWorkerCompletionProof(t.Context(), msgs, workercompletion.SourceRevision{})
	if len(proof.VisualArtifactIDs) != 2 {
		t.Fatalf("proof.VisualArtifactIDs = %#v", proof.VisualArtifactIDs)
	}
	digest := workercompletion.FormatWorkerDigest("implementer", "job-v", "complete", "ui done", proof, workercompletion.WorkerCompletionReport{})
	if !strings.Contains(digest, "still-1") {
		t.Fatalf("digest missing visuals: %q", digest)
	}
}

func TestBuildWorkerCompletionProofReadsStatedCommandVerdict(t *testing.T) {
	msgs := []api.Message{{
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			Content: "[cmd-1]\n" + `{"ok":true,"exit_code":0,"stages":[{"command":"./ntp_check.py --json","exit_code":0}]}`,
			Invocation: &api.InvocationReceipt{
				ID: "receipt-command", Tool: "command", Status: api.InvocationStatusCompleted,
				Evidence:      api.InvocationEvidence{Kind: "result", Ref: "message-1"},
				SourceVerdict: api.SourceVerdictPassed,
			},
		},
	}}
	proof := workercompletion.BuildWorkerCompletionProof(t.Context(), msgs, workercompletion.SourceRevision{})
	if len(proof.InvocationReceipts) != 1 || proof.InvocationReceipts[0].Verdict != api.SourceVerdictPassed {
		t.Fatalf("command verdict = %+v", proof.InvocationReceipts)
	}
}

// A check that passed while it was a tool of its own still counts in a saved chat.
func TestACheckSavedByTheRetiredToolStillPasses(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"the project's own check": {},
		"a stated check":          {"command": "go test ./..."},
	} {
		declared := "go test ./..."
		proof := workercompletion.BuildWorkerCompletionProof(t.Context(), []api.Message{{
			Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{ToolArgs: args, Invocation: &api.InvocationReceipt{
				ID: "receipt", Tool: "verify", Status: api.InvocationStatusCompleted, SourceVerdict: api.SourceVerdictPassed,
				SourceRevision: "rev", SourceRootDigest: "root",
			}},
		}}, workercompletion.SourceRevision{Revision: "rev", RootDigest: "root"})
		proof.Changed, proof.DeclaredCommand = &api.ChangedPathSummary{Files: 1}, &declared
		if status, _, refs := workercompletion.SourceEvidenceView(proof); status != workercompletion.EvidenceStatusSatisfied || !slices.Equal(refs, []string{"receipt"}) {
			t.Errorf("%s: %s with %v", name, status, refs)
		}
	}
}

func TestBuildWorkerCompletionProofChangedPathsRequireBaseline(t *testing.T) {
	msgs := []api.Message{
		{
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: "tc1", Name: "write", Args: map[string]any{"path": "src/a.go"}}},
		},
		{Role: api.MessageRoleTool, Content: `{"ok":true}`},
	}
	proof := workercompletion.BuildWorkerCompletionProof(t.Context(), msgs, workercompletion.SourceRevision{})
	if len(proof.ChangedPaths) != 0 {
		t.Fatalf("ChangedPaths = %v, want none without leg-start baseline", proof.ChangedPaths)
	}
}

func TestCompletionProofKeepsRecordedNames(t *testing.T) {
	roots := []projectroot.RootRef{{ID: "primary", IsPrimary: true}, {ID: "secondary", Label: "docs"}}
	local := projectroot.BaselineDisplayPath(roots, "primary", "@docs/a")
	attached := projectroot.BaselineDisplayPath(roots, "secondary", "a")
	if local != "./@docs/a" || attached != "@docs/a" {
		t.Fatalf("checkpoint names = %q and %q", local, attached)
	}

	for _, tc := range []struct {
		name   string
		paths  []string
		groups []api.ChangedPathGroup
	}{
		{"space only", []string{" "}, []api.ChangedPathGroup{{Segment: ".", Files: 1}}},
		{"siblings", []string{"z.go", " z.go", "z.go "}, []api.ChangedPathGroup{{Segment: ".", Files: 3, InScope: 1}}},
		{"root label", []string{local, attached}, []api.ChangedPathGroup{{Segment: "./@docs", Files: 1}, {Segment: "@docs", Files: 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var entries []workercompletion.ChangedEntry
			for _, path := range tc.paths {
				entries = append(entries, workercompletion.ChangedEntry{Path: path, Kind: workercompletion.ChangedEntryKindFile})
			}
			proof, err := workercompletion.BuildWorkerCompletionProofWithEntries(t.Context(), nil, entries, []string{"z.go"}, workercompletion.SourceRevision{})
			testutil.FailErr(t, "build completion proof", err)
			if !proof.WorkspaceDirty || !slices.Equal(proof.ChangedPaths, tc.paths) {
				t.Fatalf("dirty = %v, changed paths = %q, want %q", proof.WorkspaceDirty, proof.ChangedPaths, tc.paths)
			}
			summary := proof.EffectiveChangedSummary()
			if summary == nil || summary.Files != len(tc.paths) || !slices.Equal(summary.Sample, tc.paths) || !slices.Equal(summary.Groups, tc.groups) {
				t.Fatalf("summary for %q = %+v, want groups %+v", tc.paths, summary, tc.groups)
			}
		})
	}
}

func TestBuildWorkerCompletionProofMatchesMutationResultsByCallID(t *testing.T) {
	batch := api.Message{
		Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{
			{ID: "tc1", Name: "restore_version", Args: map[string]any{"path": "src/a.go"}},
			{ID: "tc2", Name: "command", Args: map[string]any{"command": "sed -i s/a/b/ src/b.go"}},
		},
	}
	okResult := func(id string) api.Message {
		result := &api.ToolResult{ToolCallID: id, Outcome: api.ToolResultOutcomeCompleted}
		if id == "tc2" {
			result.FileEdits = []api.FileEditSnapshot{{Path: "src/b.go", After: "b"}}
		}
		return api.Message{Role: api.MessageRoleTool, Content: `{"ok":true}`, ToolResult: result}
	}
	failedResult := func(id string) api.Message {
		return api.Message{
			Role:       api.MessageRoleTool,
			Content:    `{"error":"denied"}`,
			ToolResult: &api.ToolResult{ToolCallID: id, Outcome: api.ToolResultOutcomeError},
		}
	}

	for _, tc := range []struct {
		name string
		msgs []api.Message
		want []string
	}{
		{
			name: "success_then_failure",
			msgs: []api.Message{batch, okResult("tc1"), failedResult("tc2")},
			want: []string{"restore_version"},
		},
		{
			name: "failure_then_success",
			msgs: []api.Message{batch, failedResult("tc1"), okResult("tc2")},
			want: []string{"command"},
		},
		{
			name: "missing_result",
			msgs: []api.Message{batch, okResult("tc2")},
			want: []string{"command"},
		},
		{
			name: "repeated_result_after_failure",
			msgs: []api.Message{
				{
					Role:      api.MessageRoleAssistant,
					ToolCalls: []api.ToolCall{{ID: "tc1", Name: "restore_version", Args: map[string]any{"path": "src/a.go"}}},
				},
				failedResult("tc1"),
				okResult("tc1"),
			},
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof := workercompletion.BuildWorkerCompletionProof(t.Context(), tc.msgs, workercompletion.SourceRevision{})
			if len(proof.MutationTools) != len(tc.want) {
				t.Fatalf("MutationTools = %v, want %v", proof.MutationTools, tc.want)
			}
			for i := range tc.want {
				if proof.MutationTools[i] != tc.want[i] {
					t.Fatalf("MutationTools = %v, want %v", proof.MutationTools, tc.want)
				}
			}
		})
	}
}
