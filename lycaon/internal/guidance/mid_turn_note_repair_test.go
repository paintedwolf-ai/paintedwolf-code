package guidance_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestParseMidTurnNoteRepairControl(t *testing.T) {
	cases := []struct {
		name      string
		text      string
		wantOK    bool
		wantToken string
		wantBody  string
	}{
		{
			name:      "valid control on first line",
			text:      "[repair-note: abc123]\nChecking the build [read#1].",
			wantOK:    true,
			wantToken: "abc123",
			wantBody:  "Checking the build [read#1].",
		},
		{
			name:      "valid control after leading blank lines",
			text:      "\n  \n[repair-note: tok-9]\n\nLine one [read#1].\nLine two.",
			wantOK:    true,
			wantToken: "tok-9",
			wantBody:  "Line one [read#1].\nLine two.",
		},
		{
			name:   "fenced markdown code block is literal",
			text:   "```markdown\n[repair-note: abc123]\nChecking the build [read#1].\n```",
			wantOK: false,
		},
		{
			name:   "plain fenced code block is literal",
			text:   "```\n[repair-note: abc123]\nChecking the build [read#1].\n```",
			wantOK: false,
		},
		{
			name:   "indented code block is literal",
			text:   "    [repair-note: abc123]\n    Checking the build [read#1].",
			wantOK: false,
		},
		{
			name:   "inline code span is literal",
			text:   "`[repair-note: abc123]`\nChecking the build [read#1].",
			wantOK: false,
		},
		{
			name:   "control on second non-blank line is not control",
			text:   "Hello\n[repair-note: abc123]\nChecking the build.",
			wantOK: false,
		},
		{
			name:   "trailing prose on control line is not standalone",
			text:   "[repair-note: abc123] Checking the build [read#1].",
			wantOK: false,
		},
		{
			name:   "empty token rejected",
			text:   "[repair-note: ]\nChecking the build [read#1].",
			wantOK: false,
		},
		{
			name:   "whitespace inside token rejected",
			text:   "[repair-note: abc 123]\nChecking the build [read#1].",
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := guidance.ParseMidTurnNoteRepairControl(tc.text)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (got=%+v)", ok, tc.wantOK, got)
			}
			if !ok {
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

	// Live evidence after tool dispatch includes a NEW handle (cmd#2) from the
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
		if val.Reason != guidance.MidTurnNoteHandleUngroundCode {
			t.Fatalf("reason = %q, want %q", val.Reason, guidance.MidTurnNoteHandleUngroundCode)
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
		if val.Valid || val.Reason != guidance.MidTurnNoteUngroundedCode {
			t.Fatalf("got valid=%v reason=%q, want %q", val.Valid, val.Reason, guidance.MidTurnNoteUngroundedCode)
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
