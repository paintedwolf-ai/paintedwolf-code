package evidence_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/surveyjson"
	"github.com/lycaon/lycaon/pkg/api"
)

// Command, opaque and structured-event records verify by verbatim substring of
// the captured body, whatever their kind.
func TestVerbatimShapesAcceptCapturedTextAndRejectAlteredText(t *testing.T) {
	body := []string{"exit status 0: 14 packages compiled cleanly"}
	for _, shape := range []string{evidence.ShapeCommand, evidence.ShapeOpaque, evidence.ShapeStructuredEvent} {
		t.Run(shape, func(t *testing.T) {
			ev := evidence.Ledger{Handles: map[string]evidence.Record{
				"probe#1": {Handle: "probe#1", Kind: "probe", Shape: shape, Body: body},
			}}
			if ok, reason := evidence.VerifyHandle(ev, "probe#1", evidence.Claim{Excerpt: "14 packages compiled cleanly"}); !ok {
				t.Fatalf("verbatim excerpt rejected: %q", reason)
			}
			if ok, _ := evidence.VerifyHandle(ev, "probe#1", evidence.Claim{Excerpt: "15 packages compiled cleanly"}); ok {
				t.Fatal("altered excerpt accepted")
			}
		})
	}
}

func TestCommandProgramExcerptsUseDeliveredStreams(t *testing.T) {
	const stdout = "say \"hello\" again\npath C:\\work\\sample\nbefore\tafter marker\ncafé λ notes\nUnicode left\u2028right tail\n     1\tacross first\n     2\tsecond line\nstyled \x1b[31mred\x1b[0m text\nlast stdout phrase\n"
	const stderr = "first stderr phrase\n"
	status := 0
	receipt := &api.CommandProgramReceipt{ID: "program-1", ParentReceiptID: "invocation-1", State: "completed", StatusCode: &status}
	envelope, err := surveyjson.Marshal(map[string]any{
		"program_id": receipt.ID,
		"detail_ref": "output:program-source:" + receipt.ID,
		"state":      receipt.State,
		"status":     status,
		"stdout":     stdout,
		"stderr":     stderr,
	})
	testutil.FailErr(t, "encode outcome", err)
	rec := evidence.BuildProgramObservation("command", receipt, string(envelope))
	for _, shape := range []string{evidence.ShapeCommand, evidence.ShapeOpaque} {
		t.Run(shape, func(t *testing.T) {
			rec := rec
			rec.Shape = shape
			for _, tc := range []struct {
				excerpt string
				match   bool
			}{
				{"", true},
				{"say \"hello\" again", true},
				{"path C:\\work\\sample", true},
				{"before\tafter marker", true},
				{"café λ notes", true},
				{"Unicode left right tail", true},
				{"across first second line", true},
				{"styled red text", true},
				{"first stderr phrase", true},
				{"last stdout phrase first stderr phrase", false},
				{"red", false},
				{"output:program-source:", false},
				{"program_id", false},
				{"detail_ref", false},
				{"\"state\":", false},
			} {
				t.Run(tc.excerpt, func(t *testing.T) {
					if got, reason := evidence.VerifyRecord(rec, evidence.Claim{Excerpt: tc.excerpt}); got != tc.match {
						t.Fatalf("excerpt verified=%t, want %t, reason=%q", got, tc.match, reason)
					}
				})
			}
		})
	}
}
