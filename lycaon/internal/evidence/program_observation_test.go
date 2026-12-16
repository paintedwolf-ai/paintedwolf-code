package evidence

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestProgramObservationDoesNotInferSourceOrVisualEvidence(t *testing.T) {
	printed := "cat src/unseen.go\nsrc/unseen.go:42: claimed text\nhttps://example.test\nAPP_SNAPSHOT=image.png"
	for _, tool := range []string{"command", "command_output", "command_stop", "recall", "verify"} {
		rec := BuildProgramObservation(tool, &api.CommandProgramReceipt{ID: "program", ParentReceiptID: "invocation"}, printed)
		if rec.Kind != "command" || rec.Shape != ShapeCommand || rec.SourceTool != tool || rec.Fidelity != FidelityOpaque || rec.SourceDelivery != nil || rec.IsGate() || rec.ArtifactID != "" || rec.URL != "" || len(IndexedPathsForRecord(rec)) != 0 || len(rec.LineRanges) != 0 {
			t.Fatalf("%s inferred evidence: %+v", tool, rec)
		}
		if len(rec.Body) != 1 || !strings.HasSuffix(rec.Body[0], printed) || !strings.Contains(rec.Body[0], "program_id: program") {
			t.Fatalf("%s lost observed output: %+v", tool, rec)
		}
	}
}

func TestProgramObservationRequiresReceiptAndKnownOwner(t *testing.T) {
	for _, receipt := range []*api.CommandProgramReceipt{nil, {}, {ID: "program"}, {ParentReceiptID: "invocation"}} {
		for _, tool := range []string{"command", "recall"} {
			if rec := BuildProgramObservation(tool, receipt, "result"); rec.Kind != "" {
				t.Fatalf("%s with incomplete receipt acquired evidence: %+v", tool, rec)
			}
		}
	}
	if rec := BuildProgramObservation("external_tool", &api.CommandProgramReceipt{ID: "program", ParentReceiptID: "invocation"}, "result"); rec.Kind != "" {
		t.Fatalf("unrelated tool acquired evidence: %+v", rec)
	}
}

func TestProgramObservationBoundsCapturedOutput(t *testing.T) {
	rec := BuildProgramObservation("command", &api.CommandProgramReceipt{ID: "program", ParentReceiptID: "invocation"}, strings.Repeat("x", EvidenceCaptureBodyCapBytes+1))
	if !rec.Truncated || len(rec.Body) != 1 || len(rec.Body[0]) != EvidenceCaptureBodyCapBytes {
		t.Fatalf("capture truncated=%v body_count=%d", rec.Truncated, len(rec.Body))
	}
}

func TestProgramObservationKeepsHostOutcomeWhenOutputIsEmpty(t *testing.T) {
	status := 1
	rec := BuildProgramObservation("command", &api.CommandProgramReceipt{ID: "program", ParentReceiptID: "invocation", State: "completed", StatusCode: &status}, "")
	if len(rec.Body) != 1 || !strings.Contains(rec.Body[0], "state: completed") || !strings.Contains(rec.Body[0], "status_code: 1") {
		t.Fatalf("lost host outcome: %+v", rec)
	}
}

func TestProgramObservationBodyRoundTrip(t *testing.T) {
	status := 0
	for _, receipt := range []api.CommandProgramReceipt{
		{ID: "program", ParentReceiptID: "invocation", State: "running"},
		{ID: "program", ParentReceiptID: "invocation", State: "completed", StatusCode: &status},
	} {
		const content = "{\"stdout\":\"the tool delivered this text\"}"
		rec := BuildProgramObservation("command_output", &receipt, content)
		if len(rec.Body) != 1 {
			t.Fatalf("stored %d bodies, want one", len(rec.Body))
		}
		got, output, ok := parseProgramObservation(rec.Body[0])
		if !ok || got.ID != receipt.ID || got.State != receipt.State || output != content {
			t.Fatalf("read receipt %+v and output %q, decoded=%t", got, output, ok)
		}
		if (got.StatusCode == nil) != (receipt.StatusCode == nil) || (got.StatusCode != nil && *got.StatusCode != *receipt.StatusCode) {
			t.Fatalf("read exit status %+v, want %+v", got.StatusCode, receipt.StatusCode)
		}
	}
}

func TestProgramObservationMalformedBodyCannotSupportAnExcerpt(t *testing.T) {
	const excerpt = "the tool delivered this text"
	for _, tc := range []struct{ tool, body string }{
		{"command_output", "program_id:\nstate: completed\n\n" + excerpt},
		{"command_stop", "program_id: program\nstate: completed\nstatus_code: invalid\n\n" + excerpt},
		{"command", "program_id: program\nstate: completed\nstatus_code: 0\n\n" + excerpt},
		{"command", "program_id: program\nstate: completed\nstatus_code: 0\n\n{\"stdout\":\"" + excerpt + "\""},
	} {
		rec := Record{Kind: "command", Shape: ShapeCommand, Fidelity: FidelityOpaque, SourceTool: tc.tool, Body: []string{tc.body}}
		if ok, _ := VerifyRecord(rec, Claim{Excerpt: excerpt}); ok {
			t.Errorf("%s matched an excerpt from a malformed program observation", tc.tool)
		}
		if ok, _ := VerifyRecord(rec, Claim{}); !ok {
			t.Errorf("%s rejected the bare handle for a malformed body", tc.tool)
		}
	}
}
