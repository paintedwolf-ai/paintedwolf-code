package guidance_test

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestParseMidTurnNoteRepairControl(t *testing.T) {
	cases := []struct {
		name       string
		text       string
		wantStatus guidance.MidTurnNoteRepairParseStatus
		wantToken  string
		wantBody   string
	}{
		{
			name:       "valid control on first line",
			text:       "[repair-note: abc123]\nChecking the build [read#1].",
			wantStatus: guidance.MidTurnNoteRepairValidControl,
			wantToken:  "abc123",
			wantBody:   "Checking the build [read#1].",
		},
		{
			name:       "valid control after leading blank lines",
			text:       "\n  \n[repair-note: tok-9]\n\nLine one [read#1].\nLine two.",
			wantStatus: guidance.MidTurnNoteRepairValidControl,
			wantToken:  "tok-9",
			wantBody:   "Line one [read#1].\nLine two.",
		},
		{
			name:       "fenced markdown code block is literal",
			text:       "```markdown\n[repair-note: abc123]\nChecking the build [read#1].\n```",
			wantStatus: guidance.MidTurnNoteRepairNotControl,
		},
		{
			name:       "plain fenced code block is literal",
			text:       "```\n[repair-note: abc123]\nChecking the build [read#1].\n```",
			wantStatus: guidance.MidTurnNoteRepairNotControl,
		},
		{
			name:       "indented code block is literal",
			text:       "    [repair-note: abc123]\n    Checking the build [read#1].",
			wantStatus: guidance.MidTurnNoteRepairNotControl,
		},
		{
			name:       "inline code span is literal",
			text:       "`[repair-note: abc123]`\nChecking the build [read#1].",
			wantStatus: guidance.MidTurnNoteRepairNotControl,
		},
		{
			name:       "control on second non-blank line is not control",
			text:       "Hello\n[repair-note: abc123]\nChecking the build.",
			wantStatus: guidance.MidTurnNoteRepairNotControl,
		},
		{
			name:       "trailing prose on control line is malformed control",
			text:       "[repair-note: abc123] Checking the build [read#1].",
			wantStatus: guidance.MidTurnNoteRepairMalformedControl,
		},
		{
			name:       "empty token is malformed control",
			text:       "[repair-note: ]\nChecking the build [read#1].",
			wantStatus: guidance.MidTurnNoteRepairMalformedControl,
		},
		{
			name:       "whitespace inside token is malformed control",
			text:       "[repair-note: abc 123]\nChecking the build [read#1].",
			wantStatus: guidance.MidTurnNoteRepairMalformedControl,
		},
		{
			name:       "unclosed control header is malformed control",
			text:       "[repair-note: abc123\nChecking the build [read#1].",
			wantStatus: guidance.MidTurnNoteRepairMalformedControl,
		},
		{
			name:       "control line with trailing backtick span is malformed control",
			text:       "[repair-note: abc123] trailing `code` span\nBody.",
			wantStatus: guidance.MidTurnNoteRepairMalformedControl,
		},
		{
			name:       "control header with backtick inside token is malformed control",
			text:       "[repair-note: `abc123`]\nBody.",
			wantStatus: guidance.MidTurnNoteRepairMalformedControl,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := guidance.ParseMidTurnNoteRepairControl(tc.text)
			if got.Status != tc.wantStatus {
				t.Fatalf("status = %v, want %v (got=%+v)", got.Status, tc.wantStatus, got)
			}
			if got.Status != guidance.MidTurnNoteRepairValidControl {
				return
			}
			if got.Token != tc.wantToken || got.Body != tc.wantBody {
				t.Fatalf("got = %+v, want token=%q body=%q", got, tc.wantToken, tc.wantBody)
			}
		})
	}
}

func TestValidateMidTurnNoteRepairBoundaryAndNarrative(t *testing.T) {
	preDispatch := guidance.CloseoutEvidence{
		Ledger: evidence.AssembleLedger([]evidence.Record{
			{
				Handle:     "read#1",
				Kind:       "read",
				Shape:      evidence.ShapeFileRegion,
				SourceTool: "read",
				Path:       "main.go",
				LineRanges: []evidence.LineRange{{Start: 1, End: 20}},
				Body:       []string{"package main"},
			},
		}),
	}
	boundaryJSON, err := guidance.CaptureMidTurnEvidenceBoundary(preDispatch, nil)
	testutil.FailErr(t, "capture boundary", err)
	boundary, err := guidance.ParseMidTurnEvidenceBoundary(boundaryJSON)
	testutil.FailErr(t, "parse boundary", err)

	// Live evidence after tool dispatch includes a NEW handle (command#2) from the
	// carrier's own dispatched tool call.
	postDispatch := guidance.CloseoutEvidence{
		Ledger: evidence.AssembleLedger([]evidence.Record{
			{
				Handle:     "read#1",
				Kind:       "read",
				Shape:      evidence.ShapeFileRegion,
				SourceTool: "read",
				Path:       "main.go",
				LineRanges: []evidence.LineRange{{Start: 1, End: 20}},
				Body:       []string{"package main"},
			},
			{
				Handle:     "command#2",
				Kind:       "command",
				Shape:      evidence.ShapeCommand,
				SourceTool: "command",
				Body:       []string{"ok"},
			},
		}),
	}

	orig := "Inspecting the startup handler before editing."

	t.Run("valid pre-dispatch citation accepted", func(t *testing.T) {
		val := guidance.ValidateMidTurnNoteRepair(guidance.MidTurnNoteRepairValidationInput{
			OriginalText:  orig,
			CandidateBody: "Inspecting the startup handler before editing [read#1].",
			SurfaceID:     "implement_routing",
			LiveEvidence:  postDispatch,
			Boundary:      boundary,
		})
		if !val.Valid {
			t.Fatalf("expected valid repair, got reason=%q", val.Reason)
		}
		if val.ContentSHA256 == "" || val.Grounding == nil {
			t.Fatalf("expected hash and grounding, got %+v", val)
		}
	})

	t.Run("post-dispatch handle cannot retroactively ground preceding draft", func(t *testing.T) {
		val := guidance.ValidateMidTurnNoteRepair(guidance.MidTurnNoteRepairValidationInput{
			OriginalText:  orig,
			CandidateBody: "Inspecting the startup handler before editing [command#2].",
			SurfaceID:     "implement_routing",
			LiveEvidence:  postDispatch,
			Boundary:      boundary,
		})
		if val.Valid {
			t.Fatalf("post-dispatch handle command#2 must NOT ground preceding draft")
		}
		if val.Reason != policycode.MidTurnNoteHandleUnground.String() {
			t.Fatalf("reason = %q, want %q", val.Reason, policycode.MidTurnNoteHandleUnground)
		}
	})

	t.Run("updated evidence behind reused handle cannot ground earlier draft", func(t *testing.T) {
		mutatedInPlace := guidance.CloseoutEvidence{
			Ledger: evidence.AssembleLedger([]evidence.Record{
				{
					Handle:     "read#1",
					Kind:       "read",
					Shape:      evidence.ShapeFileRegion,
					SourceTool: "read",
					Path:       "main.go",
					LineRanges: []evidence.LineRange{{Start: 1, End: 20}},
					Body:       []string{"package main // mutated after dispatch"},
				},
			}),
		}
		val := guidance.ValidateMidTurnNoteRepair(guidance.MidTurnNoteRepairValidationInput{
			OriginalText:  orig,
			CandidateBody: "Inspecting the startup handler before editing [read#1].",
			SurfaceID:     "implement_routing",
			LiveEvidence:  mutatedInPlace,
			Boundary:      boundary,
		})
		if val.Valid {
			t.Fatal("in-place mutated record behind reused handle read#1 must NOT ground earlier draft")
		}
	})

	t.Run("captured evidence boundary is bounded for large ledgers", func(t *testing.T) {
		recs := make([]evidence.Record, 0, 100)
		for i := 1; i <= 100; i++ {
			recs = append(recs, evidence.Record{
				Handle:     fmt.Sprintf("read#%d", i),
				Kind:       "read",
				Shape:      evidence.ShapeFileRegion,
				SourceTool: "read",
				Path:       fmt.Sprintf("file%d.go", i),
				LineRanges: []evidence.LineRange{{Start: 1, End: 5}},
				Body:       []string{"package p"},
			})
		}
		large := guidance.CloseoutEvidence{Ledger: evidence.AssembleLedger(recs)}
		raw, err := guidance.CaptureMidTurnEvidenceBoundary(large, nil)
		testutil.FailErr(t, "capture large boundary", err)
		parsed, err := guidance.ParseMidTurnEvidenceBoundary(raw)
		testutil.FailErr(t, "parse large boundary", err)
		if len(parsed.HandleDigests) > 64 {
			t.Fatalf("boundary handle count = %d, want <= 64", len(parsed.HandleDigests))
		}
	})

	t.Run("altered narrative rejected", func(t *testing.T) {
		val := guidance.ValidateMidTurnNoteRepair(guidance.MidTurnNoteRepairValidationInput{
			OriginalText:  orig,
			CandidateBody: "Finished editing the startup handler [read#1].",
			SurfaceID:     "implement_routing",
			LiveEvidence:  postDispatch,
			Boundary:      boundary,
		})
		if val.Valid || val.Reason != "narrative_changed" {
			t.Fatalf("got valid=%v reason=%q, want narrative_changed", val.Valid, val.Reason)
		}
	})

	t.Run("uncited body rejected", func(t *testing.T) {
		val := guidance.ValidateMidTurnNoteRepair(guidance.MidTurnNoteRepairValidationInput{
			OriginalText:  orig,
			CandidateBody: orig,
			SurfaceID:     "implement_routing",
			LiveEvidence:  postDispatch,
			Boundary:      boundary,
		})
		if val.Valid || val.Reason != policycode.MidTurnNoteUngrounded.String() {
			t.Fatalf("got valid=%v reason=%q, want %q", val.Valid, val.Reason, policycode.MidTurnNoteUngrounded)
		}
	})

	t.Run("empty body rejected", func(t *testing.T) {
		val := guidance.ValidateMidTurnNoteRepair(guidance.MidTurnNoteRepairValidationInput{
			OriginalText:  orig,
			CandidateBody: "   ",
			SurfaceID:     "implement_routing",
			LiveEvidence:  postDispatch,
			Boundary:      boundary,
		})
		if val.Valid || val.Reason != "empty_body" {
			t.Fatalf("got valid=%v reason=%q, want empty_body", val.Valid, val.Reason)
		}
	})
}
