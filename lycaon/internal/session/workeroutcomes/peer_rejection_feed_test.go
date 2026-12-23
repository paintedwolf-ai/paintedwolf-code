package workeroutcomes

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubPeerSessions map[string]*api.Session

func (s stubPeerSessions) Get(_ context.Context, id string) (*api.Session, error) {
	return s[id], nil
}

// siblingFeed serves two workers of one root in the same project scope.
func siblingFeed() *PeerRejectionFeed {
	sessions := stubPeerSessions{"root-1": {ID: "root-1", ProjectID: "proj-1", WorkspaceRootID: "wr-a"}}
	for _, id := range []string{"child-a", "child-b"} {
		sessions[id] = &api.Session{ID: id, ParentSessionID: "root-1", RootSessionID: "root-1", ProjectID: "proj-1", WorkspaceRootID: "wr-a", AgentType: "path-explorer"}
	}
	feed := NewPeerRejectionFeed()
	feed.SetSources(sessions, nil)
	return feed
}

func TestPeerRejectionFeedRecordsPathNotFoundPreservingExactIdentity(t *testing.T) {
	feed := siblingFeed()
	exactPath := " @docs/leading space/hooks.go "
	feed.RecordForChild(t.Context(), "child-a", "READ_PATH_NOT_FOUND", guidance.ToolResultFacts{
		Feedback: []api.ToolFeedback{
			{Code: "READ_PATH_NOT_FOUND", Details: map[string]any{"path": exactPath}},
		},
	})
	notes := feed.RecentForSession(t.Context(), "child-b", 5)
	if len(notes) != 1 {
		t.Fatalf("len = %d want 1", len(notes))
	}
	if notes[0].Ref != exactPath {
		t.Fatalf("ref = %q, want exact identity %q", notes[0].Ref, exactPath)
	}
	if !strings.Contains(notes[0].Summary, exactPath) {
		t.Fatalf("summary = %q, want exact identity %q", notes[0].Summary, exactPath)
	}
}

func TestPeerRejectionFeedIgnoresUnrelatedAndWithheldFeedback(t *testing.T) {
	t.Run("unrelated feedback before READ_PATH_NOT_FOUND", func(t *testing.T) {
		feed := siblingFeed()
		feed.RecordForChild(t.Context(), "child-a", "READ_PATH_NOT_FOUND", guidance.ToolResultFacts{
			Feedback: []api.ToolFeedback{
				{Code: "SURVEY_PATH_ESCAPE", Details: map[string]any{"path": "/private/secret.txt"}},
				{Code: "OTHER_ADVISORY", Details: map[string]any{"path": "unrelated/path.go"}},
				{Code: "READ_PATH_NOT_FOUND", Details: map[string]any{"path": "pkg/missing.go"}},
			},
		})
		notes := feed.RecentForSession(t.Context(), "child-b", 5)
		if len(notes) != 1 || notes[0].Ref != "pkg/missing.go" {
			t.Fatalf("notes = %+v, want matching READ_PATH_NOT_FOUND path", notes)
		}
	})

	t.Run("unrelated feedback when READ_PATH_NOT_FOUND omits path", func(t *testing.T) {
		feed := siblingFeed()
		feed.RecordForChild(t.Context(), "child-a", "READ_PATH_NOT_FOUND", guidance.ToolResultFacts{
			Feedback: []api.ToolFeedback{
				{Code: "SURVEY_PATH_ESCAPE", Details: map[string]any{"path": "/private/secret.txt"}},
				{Code: "READ_PATH_NOT_FOUND"},
			},
		})
		notes := feed.RecentForSession(t.Context(), "child-b", 5)
		if len(notes) != 1 {
			t.Fatalf("len = %d want 1", len(notes))
		}
		if notes[0].Ref != "READ_PATH_NOT_FOUND" {
			t.Fatalf("ref = %q, want code only when matching path unavailable", notes[0].Ref)
		}
		if strings.Contains(notes[0].Summary, "secret") || strings.Contains(notes[0].Summary, "shadow") {
			t.Fatalf("summary leaked unrelated/raw path: %q", notes[0].Summary)
		}
	})

	t.Run("withheld inline-only, replaced, and ContentReplaced omit path", func(t *testing.T) {
		subj := &api.FeedbackSubject{Kind: "path", ID: "secret/a.go"}
		cases := []struct {
			name  string
			facts guidance.ToolResultFacts
		}{
			{
				name: "ContentReplaced",
				facts: guidance.ToolResultFacts{
					ContentReplaced: true,
					Feedback:        []api.ToolFeedback{{Code: "READ_PATH_NOT_FOUND", Details: map[string]any{"path": "withheld/a.go"}}},
				},
			},
			{
				name: "AdvisoryInlineOnly",
				facts: guidance.ToolResultFacts{
					Feedback: []api.ToolFeedback{{Code: "READ_PATH_NOT_FOUND", AdvisoryInlineOnly: true, Details: map[string]any{"path": "withheld/b.go"}}},
				},
			},
			{
				name: "ReplacedFeedback",
				facts: guidance.ToolResultFacts{
					Feedback:         []api.ToolFeedback{{Code: "READ_PATH_NOT_FOUND", Subject: subj, Details: map[string]any{"path": "withheld/c.go"}}},
					ReplacedFeedback: []guidance.FeedbackReplacement{{Code: "READ_PATH_NOT_FOUND", Subject: subj}},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				feed := siblingFeed()
				feed.RecordForChild(t.Context(), "child-a", "READ_PATH_NOT_FOUND", tc.facts)
				notes := feed.RecentForSession(t.Context(), "child-b", 5)
				if len(notes) != 1 {
					t.Fatalf("len = %d want 1", len(notes))
				}
				if notes[0].Ref != "READ_PATH_NOT_FOUND" {
					t.Fatalf("ref = %q, want code only when feedback withheld", notes[0].Ref)
				}
				if strings.Contains(notes[0].Summary, "withheld/") {
					t.Fatalf("summary leaked withheld path: %q", notes[0].Summary)
				}
			})
		}
	})
}

func TestPeerRejectionFeedBindsRecipientScope(t *testing.T) {
	sessions := stubPeerSessions{
		"root-1":  {ID: "root-1", ProjectID: "proj-1", WorkspaceRootID: "wr-a"},
		"child-a": {ID: "child-a", ParentSessionID: "root-1", RootSessionID: "root-1", ProjectID: "proj-1", WorkspaceRootID: "wr-a", AgentType: "path-explorer"},
		"child-b": {ID: "child-b", ParentSessionID: "root-1", RootSessionID: "root-1", ProjectID: "proj-1", WorkspaceRootID: "wr-a", AgentType: "path-explorer"},
		"child-c": {ID: "child-c", ParentSessionID: "root-1", RootSessionID: "root-1", ProjectID: "proj-1", WorkspaceRootID: "wr-b", AgentType: "path-explorer"},
	}
	feed := NewPeerRejectionFeed()
	feed.SetSources(sessions, nil)
	feed.RecordForChild(context.Background(), "child-a", "READ_PATH_NOT_FOUND", guidance.ToolResultFacts{
		Feedback: []api.ToolFeedback{
			{Code: "READ_PATH_NOT_FOUND", Details: map[string]any{"path": "src/missing.go"}},
		},
	})
	if got := feed.RecentForSession(context.Background(), "child-b", 5); len(got) != 1 || got[0].Ref != "src/missing.go" {
		t.Fatalf("same-root sibling got %+v, want src/missing.go", got)
	}
	if got := feed.RecentForSession(context.Background(), "child-c", 5); len(got) != 0 {
		t.Fatalf("different-root sibling got %+v, want empty", got)
	}
}

func TestPeerRejectionFeedNeverLeaksEscapePath(t *testing.T) {
	feed := siblingFeed()
	feed.RecordForChild(t.Context(), "child-a", "SURVEY_PATH_ESCAPE", guidance.ToolResultFacts{
		Feedback: []api.ToolFeedback{
			{Code: "SURVEY_PATH_ESCAPE", Details: map[string]any{"path": "/private/secret/outside.txt"}},
		},
	})
	notes := feed.RecentForSession(t.Context(), "child-b", 5)
	if len(notes) != 1 {
		t.Fatalf("len = %d want 1, got %+v", len(notes), notes)
	}
	if notes[0].Ref != "SURVEY_PATH_ESCAPE" {
		t.Fatalf("SURVEY_PATH_ESCAPE ref = %q, want code only", notes[0].Ref)
	}
	if strings.Contains(notes[0].Summary, "outside.txt") || strings.Contains(notes[0].Summary, "/private") {
		t.Fatalf("SURVEY_PATH_ESCAPE leaked denied path in summary: %q", notes[0].Summary)
	}
}

func TestPeerRejectionFeedIgnoresRetiredAndNonShareableCodes(t *testing.T) {
	feed := siblingFeed()
	for _, tc := range []struct {
		code string
		path string
	}{
		{"GREP_PATH_NOT_FOUND", "lycaon-den/src/hooks"},
		{"FIND_PATH_NOT_FOUND", "missing"},
		{"SUMMARIZE_EMPTY", ""},
		{"PATH_OUTSIDE_PROJECT_DENIED", "/etc/passwd"},
	} {
		var facts guidance.ToolResultFacts
		if tc.path != "" {
			facts.Feedback = []api.ToolFeedback{{Code: tc.code, Details: map[string]any{"path": tc.path}}}
		}
		feed.RecordForChild(t.Context(), "child-a", tc.code, facts)
	}
	if got := feed.RecentForSession(t.Context(), "child-b", 5); len(got) != 0 {
		t.Fatalf("expected no peer notes for retired/non-shareable codes, got %+v", got)
	}
}

func TestPeerRejectionFeedDedupsAdjacent(t *testing.T) {
	feed := siblingFeed()
	facts := guidance.ToolResultFacts{
		Feedback: []api.ToolFeedback{
			{Code: "READ_PATH_NOT_FOUND", Details: map[string]any{"path": "missing"}},
		},
	}
	feed.RecordForChild(t.Context(), "child-a", "READ_PATH_NOT_FOUND", facts)
	feed.RecordForChild(t.Context(), "child-b", "READ_PATH_NOT_FOUND", facts)
	if len(feed.RecentForSession(t.Context(), "child-b", 5)) != 1 {
		t.Fatalf("len = %d want 1 duplicate suppressed", len(feed.RecentForSession(t.Context(), "child-b", 5)))
	}
}

func TestPeerRejectionFeedSharesRepeatedCalls(t *testing.T) {
	feed := siblingFeed()
	feed.RecordForChild(t.Context(), "child-a", "DOOM_LOOP_REPEAT", guidance.ToolResultFacts{})
	if notes := feed.RecentForSession(t.Context(), "child-b", 5); len(notes) != 1 || notes[0].Ref != "DOOM_LOOP_REPEAT" {
		t.Fatalf("notes = %+v, want the repeated call", notes)
	}
}
