package citationmd

import (
	"slices"
	"strings"
	"testing"
)

func TestHandleRangesExpandEveryHandleAndLeaveNoRemnant(t *testing.T) {
	t.Parallel()
	opts := Options{
		KnownHandleKind: registeredKinds("terminal_session", "command", "read"),
		KindNamesNoFile: registeredKinds("terminal_session", "command"),
	}
	cases := []struct {
		name        string
		source      string
		wantHandles []string
		wantShown   string
	}{
		{
			name:        "adjacent bracket shorthand hyphen",
			source:      "fix the far end at Hanover [terminal_session#32]-[#35].",
			wantHandles: []string{"terminal_session#32", "terminal_session#33", "terminal_session#34", "terminal_session#35"},
			wantShown:   "fix the far end at Hanover.",
		},
		{
			name:        "adjacent bracket shorthand en dash",
			source:      "payment evidence [terminal_session#43]–[#46].",
			wantHandles: []string{"terminal_session#43", "terminal_session#44", "terminal_session#45", "terminal_session#46"},
			wantShown:   "payment evidence.",
		},
		{
			name:        "adjacent bracket shorthand em dash",
			source:      "payment evidence [terminal_session#43]—[#45].",
			wantHandles: []string{"terminal_session#43", "terminal_session#44", "terminal_session#45"},
			wantShown:   "payment evidence.",
		},
		{
			name:        "adjacent bracket shorthand spaced hyphen",
			source:      "payment evidence [terminal_session#43] - [#45].",
			wantHandles: []string{"terminal_session#43", "terminal_session#44", "terminal_session#45"},
			wantShown:   "payment evidence.",
		},
		{
			name:        "adjacent bracket repeated kind hyphen",
			source:      "payment evidence [terminal_session#43]-[terminal_session#45].",
			wantHandles: []string{"terminal_session#43", "terminal_session#44", "terminal_session#45"},
			wantShown:   "payment evidence.",
		},
		{
			name:        "adjacent bracket repeated kind spaced en dash",
			source:      "payment evidence [terminal_session#43] – [terminal_session#45].",
			wantHandles: []string{"terminal_session#43", "terminal_session#44", "terminal_session#45"},
			wantShown:   "payment evidence.",
		},
		{
			name:        "adjacent bracket worker prefix with hyphen",
			source:      "worker run [my-worker:terminal_session#10]-[#12].",
			wantHandles: []string{"my-worker:terminal_session#10", "my-worker:terminal_session#11", "my-worker:terminal_session#12"},
			wantShown:   "worker run.",
		},
		{
			name:        "adjacent bracket equal bounds",
			source:      "single [terminal_session#32]-[#32].",
			wantHandles: []string{"terminal_session#32"},
			wantShown:   "single.",
		},
		{
			name:        "unbracketed right shorthand",
			source:      "played [terminal_session#32]-#34.",
			wantHandles: []string{"terminal_session#32", "terminal_session#33", "terminal_session#34"},
			wantShown:   "played.",
		},
		{
			name:        "single bracket hash range",
			source:      "played [terminal_session#32-#35].",
			wantHandles: []string{"terminal_session#32", "terminal_session#33", "terminal_session#34", "terminal_session#35"},
			wantShown:   "played.",
		},
		{
			name:        "single bracket numeric range",
			source:      "played [terminal_session#32-35].",
			wantHandles: []string{"terminal_session#32", "terminal_session#33", "terminal_session#34", "terminal_session#35"},
			wantShown:   "played.",
		},
		{
			name:        "single bracket repeated kind range",
			source:      "played [terminal_session#32-terminal_session#34].",
			wantHandles: []string{"terminal_session#32", "terminal_session#33", "terminal_session#34"},
			wantShown:   "played.",
		},
		{
			name:        "single bracket spaced range",
			source:      "played [terminal_session#32 - #34].",
			wantHandles: []string{"terminal_session#32", "terminal_session#33", "terminal_session#34"},
			wantShown:   "played.",
		},
		{
			name:        "single bracket spaced numeric range",
			source:      "played [terminal_session#32 - 34].",
			wantHandles: []string{"terminal_session#32", "terminal_session#33", "terminal_session#34"},
			wantShown:   "played.",
		},
		{
			name:        "single bracket en dash range",
			source:      "played [terminal_session#32–#34].",
			wantHandles: []string{"terminal_session#32", "terminal_session#33", "terminal_session#34"},
			wantShown:   "played.",
		},
		{
			name:        "single bracket range with remark",
			source:      "played [terminal_session#32-#34 playback].",
			wantHandles: []string{"terminal_session#32", "terminal_session#33", "terminal_session#34"},
			wantShown:   "played.",
		},
		{
			name:        "single bracket words before range",
			source:      "played [see terminal_session#32-#34].",
			wantHandles: []string{"terminal_session#32", "terminal_session#33", "terminal_session#34"},
			wantShown:   "played.",
		},
		{
			name:        "single bracket range in group",
			source:      "played [terminal_session#32-#34, command#4].",
			wantHandles: []string{"terminal_session#32", "terminal_session#33", "terminal_session#34", "command#4"},
			wantShown:   "played.",
		},
		{
			name:        "single bracket comma shorthand handles",
			source:      "played [terminal_session#32, #34-#35].",
			wantHandles: []string{"terminal_session#32", "terminal_session#34", "terminal_session#35"},
			wantShown:   "played.",
		},
		{
			name:        "single bracket worker prefix range",
			source:      "worker [w1:terminal_session#2-#4].",
			wantHandles: []string{"w1:terminal_session#2", "w1:terminal_session#3", "w1:terminal_session#4"},
			wantShown:   "worker.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc := Parse(tc.source, opts)
			if len(doc.Issues) != 0 {
				t.Fatalf("Parse(%q) issues = %+v, want none", tc.source, doc.Issues)
			}
			var gotHandles []string
			for _, occ := range doc.Occurrences {
				if occ.Citation != nil {
					gotHandles = append(gotHandles, occ.Citation.Handle)
				}
			}
			if !slices.Equal(gotHandles, tc.wantHandles) {
				t.Fatalf("Parse(%q) handles = %v, want %v", tc.source, gotHandles, tc.wantHandles)
			}
			if got := Project(doc); got != tc.wantShown {
				t.Fatalf("Project(%q) = %q, want %q", tc.source, got, tc.wantShown)
			}
		})
	}
}

func TestMalformedHandleRangesStayVisibleAndLeaveNoHalf(t *testing.T) {
	t.Parallel()
	opts := Options{
		KnownHandleKind: registeredKinds("terminal_session", "command", "read"),
		KindNamesNoFile: registeredKinds("terminal_session", "command"),
	}
	cases := []struct {
		name     string
		source   string
		wantCode IssueCode
		wantText string
	}{
		{"descending adjacent", "fix [terminal_session#35]-[#32].", IssueInvalidRange, "fix."},
		{"zero end adjacent", "fix [terminal_session#32]-[#0].", IssueInvalidRange, "fix."},
		{"huge adjacent range", "fix [terminal_session#1]-[#999999].", IssueInvalidRange, "fix."},
		{"non-numeric adjacent", "fix [terminal_session#32]-[#bad].", IssueMalformedCitation, "fix."},
		{"empty hash adjacent", "fix [terminal_session#32]-[#].", IssueMalformedCitation, "fix."},
		{"missing hash adjacent", "fix [terminal_session#32]-[35].", IssueMalformedCitation, "fix."},
		{"mismatched kind adjacent", "fix [terminal_session#32]-[command#35].", IssueMalformedCitation, "fix."},
		{"chained adjacent range", "fix [terminal_session#32]-[#35]-[#38].", IssueMalformedCitation, "fix."},
		{"coordinate on adjacent end", "fix [terminal_session#32]-[terminal_session#35:2].", IssueMalformedCitation, "fix."},
		{"unterminated adjacent range", "fix [terminal_session#32]-[#35", IssueUnterminatedNode, "fix"},
		{"descending single bracket", "fix [terminal_session#35-#32].", IssueInvalidRange, "fix."},
		{"descending single numeric", "fix [terminal_session#35-32].", IssueInvalidRange, "fix."},
		{"huge single range", "fix [terminal_session#1-#999999].", IssueInvalidRange, "fix."},
		{"non-numeric single", "fix [terminal_session#32-#abc].", IssueMalformedCitation, "fix."},
		{"mismatched kind single", "fix [terminal_session#32-command#35].", IssueMalformedCitation, "fix."},
		{"coordinate on start single", "fix [terminal_session#32:1-#35].", IssueMalformedCitation, "fix."},
		{"coordinate on end single", "fix [terminal_session#32-#35:1].", IssueMalformedCitation, "fix."},
		{"unbracketed bad shorthand", "fix [terminal_session#32]-#bad.", IssueMalformedCitation, "fix."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc := Parse(tc.source, opts)
			if len(doc.Occurrences) != 0 {
				t.Fatalf("Parse(%q) occurrences = %+v, want none", tc.source, doc.Occurrences)
			}
			if len(doc.Issues) != 1 || doc.Issues[0].Code != tc.wantCode {
				t.Fatalf("Parse(%q) issues = %+v, want [%s]", tc.source, doc.Issues, tc.wantCode)
			}
			got := Project(doc)
			if got != tc.wantText {
				t.Fatalf("Project(%q) = %q, want %q", tc.source, got, tc.wantText)
			}
			if strings.Contains(got, "#") || strings.Contains(got, "[") || strings.Contains(got, "]") {
				t.Fatalf("Project(%q) leaked remnant: %q", tc.source, got)
			}
		})
	}
}

func TestWordsInsideHandleBracketsBelongToCitation(t *testing.T) {
	t.Parallel()
	opts := Options{
		KnownHandleKind: registeredKinds("terminal_session", "task", "read"),
		KindNamesNoFile: registeredKinds("terminal_session", "task"),
	}
	cases := []struct {
		source string
		want   string
	}{
		{"the call hits the list [terminal_session#23 traceback].", "the call hits the list."},
		{"It passed [task#4 round 4].", "It passed."},
		{"It passed [task#4 done].", "It passed."},
		{"It is there [read#1 see below]", "It is there"},
		{"It is there [read#1 Makefile].", "It is there."},
		{"It is there [see read#1].", "It is there."},
		{"It is there [read#1, reader finding].", "It is there."},
		{"It is there [read#1 a.go:3 traceback].", "It is there."},
		{"It fell [a.go:3: the (second) loop].", "It fell."},
		{"It fell [a.go:3 via reader's finding].", "It fell."},
	}
	for _, tc := range cases {
		doc := Parse(tc.source, opts)
		if len(doc.Issues) != 0 || len(doc.Occurrences) != 1 {
			t.Fatalf("Parse(%q) = occ %+v issues %+v", tc.source, doc.Occurrences, doc.Issues)
		}
		if got := Render(doc, func(Occurrence) Rendition { return Rendition{} }); got != tc.want {
			t.Fatalf("Render(%q) = %q, want %q", tc.source, got, tc.want)
		}
	}
	// When a handle citation also names a file, words beside the handle still belong to the citation.
	doc := Parse("It is there [read#1 a.go:3 traceback].", opts)
	if got := Project(doc); got != "It is there [a.go:3](a.go#L3)." {
		t.Fatalf("Project handle+path+words = %q, want %q", got, "It is there [a.go:3](a.go#L3).")
	}
}

func TestNonRangeBracketsStayDistinct(t *testing.T) {
	t.Parallel()
	opts := Options{KnownHandleKind: registeredKinds("terminal_session", "command")}
	// Standalone [#12] stays prose.
	if doc := Parse("See issue [#12].", opts); len(doc.Occurrences) != 0 || len(doc.Issues) != 0 || Project(doc) != "See issue [#12]." {
		t.Fatalf("standalone [#12]: occ=%+v issues=%+v proj=%q", doc.Occurrences, doc.Issues, Project(doc))
	}
	// Spaced em-dash between two full handles is two citations, not an expanded range.
	if doc := Parse("Done [command#30] — [command#35] confirmed.", opts); len(doc.Occurrences) != 2 || len(doc.Issues) != 0 {
		t.Fatalf("spaced em-dash: occ=%+v issues=%+v", doc.Occurrences, doc.Issues)
	}
	// Handle followed by dash and Markdown link keeps the link untouched.
	if doc := Parse("See [terminal_session#32]-[docs](https://example.test).", opts); len(doc.Issues) != 0 || len(doc.Occurrences) != 2 {
		t.Fatalf("handle before link: occ=%+v issues=%+v", doc.Occurrences, doc.Issues)
	}
}
