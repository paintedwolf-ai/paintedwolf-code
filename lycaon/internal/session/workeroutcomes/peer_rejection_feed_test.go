package workeroutcomes

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPeerRejectionFeedRecordsPathNotFound(t *testing.T) {
	feed := NewPeerRejectionFeed()
	content := "Rejected: path lycaon-den/src/hooks does not exist.\n\nCause: The path argument does not exist in project scope.\nCode: READ_PATH_NOT_FOUND"
	feed.RecordPeerToolReject("root-1", "job-a", "READ_PATH_NOT_FOUND", content, guidance.ToolResultFacts{
		Feedback: []api.ToolFeedback{
			{Code: "READ_PATH_NOT_FOUND", Details: map[string]any{"path": "lycaon-den/src/hooks"}},
		},
	})
	notes := feed.RecentForRoot("root-1", 5)
	if len(notes) != 1 {
		t.Fatalf("len = %d want 1", len(notes))
	}
	if notes[0].Ref != "lycaon-den/src/hooks" {
		t.Fatalf("ref = %q", notes[0].Ref)
	}
}

func TestPeerRejectionFeedNeverLeaksEscapeOrOutsidePaths(t *testing.T) {
	feed := NewPeerRejectionFeed()
	// SURVEY_PATH_ESCAPE must never echo raw content or leak the denied path in Ref or Summary.
	feed.RecordPeerToolReject("root-1", "job-a", "SURVEY_PATH_ESCAPE", "Rejected: /private/secret/outside.txt escapes root\nCode: SURVEY_PATH_ESCAPE", guidance.ToolResultFacts{
		Feedback: []api.ToolFeedback{
			{Code: "SURVEY_PATH_ESCAPE", Details: map[string]any{"path": "/private/secret/outside.txt"}},
		},
	})
	// READ_PATH_NOT_FOUND without an authorized project-relative path must not fall back to raw content.
	feed.RecordPeerToolReject("root-1", "job-a", "READ_PATH_NOT_FOUND", "Rejected: /etc/shadow missing", guidance.ToolResultFacts{
		Feedback: []api.ToolFeedback{
			{Code: "READ_PATH_NOT_FOUND", Details: map[string]any{"path": "/etc/shadow"}},
		},
	})
	feed.RecordPeerToolReject("root-1", "job-a", "READ_PATH_NOT_FOUND", "Rejected: ../outside missing", guidance.ToolResultFacts{
		Feedback: []api.ToolFeedback{
			{Code: "READ_PATH_NOT_FOUND", Details: map[string]any{"path": "../outside"}},
		},
	})
	notes := feed.RecentForRoot("root-1", 5)
	if len(notes) != 1 {
		t.Fatalf("len = %d want 1 (only sanitized SURVEY_PATH_ESCAPE note), got %+v", len(notes), notes)
	}
	if notes[0].Ref != "SURVEY_PATH_ESCAPE" {
		t.Fatalf("SURVEY_PATH_ESCAPE ref = %q, want code only", notes[0].Ref)
	}
	if strings.Contains(notes[0].Summary, "outside.txt") || strings.Contains(notes[0].Summary, "/private") {
		t.Fatalf("SURVEY_PATH_ESCAPE leaked denied path in summary: %q", notes[0].Summary)
	}
}

func TestPeerRejectionFeedIgnoresRetiredAndNonShareableCodes(t *testing.T) {
	feed := NewPeerRejectionFeed()
	for _, tc := range []struct {
		code    string
		content string
		path    string
	}{
		{"GREP_PATH_NOT_FOUND", "Rejected: retired grep code\nCode: GREP_PATH_NOT_FOUND", "lycaon-den/src/hooks"},
		{"FIND_PATH_NOT_FOUND", "Rejected: retired find code\nCode: FIND_PATH_NOT_FOUND", "missing"},
		{"SUMMARIZE_EMPTY", "Rejected: retired summarize code\nCode: SUMMARIZE_EMPTY", ""},
		{"PATH_OUTSIDE_PROJECT_DENIED", "Rejected: denied root\nCode: PATH_OUTSIDE_PROJECT_DENIED", "/etc/passwd"},
	} {
		var facts guidance.ToolResultFacts
		if tc.path != "" {
			facts.Feedback = []api.ToolFeedback{{Code: tc.code, Details: map[string]any{"path": tc.path}}}
		}
		feed.RecordPeerToolReject("root-1", "job-a", tc.code, tc.content, facts)
	}
	if got := feed.RecentForRoot("root-1", 5); len(got) != 0 {
		t.Fatalf("expected no peer notes for retired/non-shareable codes, got %+v", got)
	}
}

func TestPeerRejectionFeedDedupsAdjacent(t *testing.T) {
	feed := NewPeerRejectionFeed()
	content := "Rejected: path missing does not exist.\nCode: READ_PATH_NOT_FOUND"
	facts := guidance.ToolResultFacts{
		Feedback: []api.ToolFeedback{
			{Code: "READ_PATH_NOT_FOUND", Details: map[string]any{"path": "missing"}},
		},
	}
	feed.RecordPeerToolReject("root-1", "job-a", "READ_PATH_NOT_FOUND", content, facts)
	feed.RecordPeerToolReject("root-1", "job-b", "READ_PATH_NOT_FOUND", content, facts)
	if len(feed.RecentForRoot("root-1", 5)) != 1 {
		t.Fatalf("len = %d want 1 duplicate suppressed", len(feed.RecentForRoot("root-1", 5)))
	}
}

func TestPeerRejectSummaryDoomLoop(t *testing.T) {
	if got := peerRejectSummary("DOOM_LOOP_REPEAT", guidance.ToolResultFacts{}, "Rejected: Identical grep call blocked after 8 repeats.\nCode: DOOM_LOOP_REPEAT"); got == "" {
		t.Fatal("expected doom loop summary")
	}
}
