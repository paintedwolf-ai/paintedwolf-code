package guidance

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/policycode"
)

func repairOptions() citationmd.Options {
	return citationmd.Options{KnownPath: func(name string) bool { return name == "LICENSE" }}
}

// retainedFor is a cycle refused once on draft.
func retainedFor(content string, reportPhase bool, forcedBy ...string) RetainedCloseout {
	retained := RetainedCloseout{Active: true, ForcedBy: forcedBy}
	retained.Retain(ReadCloseoutReport(content, RetainedCloseout{}, reportPhase, repairOptions(), nil).Draft)
	return retained
}

func repair(retained RetainedCloseout, raw string, reportPhase bool) CloseoutRead {
	return ReadCloseoutReport(raw, retained, reportPhase, repairOptions(), nil)
}

func TestCitationRepairDirectives(t *testing.T) {
	const url = "https://example.test/observed-page"
	for _, tc := range []struct {
		name, draft, raw, want string
		check                  func(t *testing.T, draft CloseoutDraft)
	}{
		{
			name:  "AC-CLO-06 a handle repair changes the occurrence and metadata, never the narrative",
			draft: "The timeout moved [read#9:42] to the caller.", raw: "[cite: c1 => read#5:42]",
			want: "The timeout moved [read#5:42] to the caller.",
			check: func(t *testing.T, draft CloseoutDraft) {
				if len(draft.CitedEvidence) != 1 || draft.CitedEvidence[0].Evidence != "read#5" || draft.CitedEvidence[0].Line != 42 {
					t.Fatalf("metadata = %+v", draft.CitedEvidence)
				}
			},
		},
		{
			name:  "AC-CLO-07 a repeated handle repairs only the targeted occurrence",
			draft: "One [read#9:1], two [read#9:2], three [read#9:3].", raw: "[cite: c2 => read#5:20]",
			want: "One [read#9:1], two [read#5:20], three [read#9:3].",
		},
		{
			name:  "AC-CLO-07 group members are separate occurrences",
			draft: "See [read#9:1, grep#2:3].", raw: "[cite: c2 => read#5:20-22]",
			want: "See [read#9:1, read#5:20-22].",
		},
		{
			name:  "AC-CLO-07 several directives apply together",
			draft: "One [read#9:1], two [read#9:2].", raw: "[cite: c2 => read#5:2]\n[cite: c1 => read#5:1]",
			want: "One [read#5:1], two [read#5:2].",
		},
		{
			name:  "a bare path value stays a citation though unobserved",
			draft: "One [read#9:1].", raw: "[cite: c1 => internal/a.go:4]",
			want: "One [internal/a.go:4].",
		},
		{
			name:  "AC-CLO-08 a URL repair keeps the label",
			draft: "Per [the RFC](https://example.test/old), done.", raw: "[cite: c1 => <" + url + ">]",
			want: "Per [the RFC](" + url + "), done.",
			check: func(t *testing.T, draft CloseoutDraft) {
				if len(draft.CitedURLs) != 1 || draft.CitedURLs[0] != url {
					t.Fatalf("urls = %v", draft.CitedURLs)
				}
			},
		},
		{
			name:  "AC-CLO-08 an autolink repair",
			draft: "Per <https://example.test/old>, done.", raw: "[cite: c1 => <" + url + ">]",
			want: "Per <" + url + ">, done.",
		},
		{
			name:  "a workspace link keeps its label",
			draft: "See [auth](internal/auth.go#L4).", raw: "[cite: c1 => internal/auth.go:7-9]",
			want: "See [auth](internal/auth.go#L7-L9).",
		},
		{
			name:  "AC-CLO-10 a full corrected Markdown changing only citations is accepted",
			draft: "One [read#9:1], and [the RFC](https://example.test/old).",
			raw:   "One [read#5:1], and [the RFC](" + url + ").",
			want:  "One [read#5:1], and [the RFC](" + url + ").",
		},
		{
			name:  "AC-CLO-10 a full corrected Markdown may drop an unsupported citation",
			draft: "One [read#9:1], two [read#5:2].", raw: "One, two [read#5:2].",
			want: "One, two [read#5:2].",
		},
		{
			name:  "a full correction may put a record in place of a displayed location",
			draft: "One [a_b.go:3-14](a_b.go#L3-L14), two [LICENSE].",
			raw:   "One [read#5], two [LICENSE](LICENSE).",
			want:  "One [read#5], two [LICENSE](LICENSE).",
		},
		{
			name:  "a full correction keeps an artifact directive it left out",
			draft: "One [read#9:1].\n[artifact:11111111-1111-1111-1111-111111111111]", raw: "One [read#5:1].",
			want: "One [read#5:1].\n\n[artifact:11111111-1111-1111-1111-111111111111]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := repair(retainedFor(tc.draft, false, policycode.InvestHandleNotObserved.String()), tc.raw, false)
			if len(read.RepairDefects) > 0 {
				t.Fatalf("defects = %+v", read.RepairDefects)
			}
			if read.Draft.Synthesis != tc.want {
				t.Fatalf("source = %q, want %q", read.Draft.Synthesis, tc.want)
			}
			if tc.check != nil {
				tc.check(t, read.Draft)
			}
		})
	}
}

// An answer sent back word for word is no changed conclusion, even when a path it
// mentions has been observed since.
func TestUnchangedAnswerStaysUnchangedAsEvidenceGrows(t *testing.T) {
	const draft = "One [read#9:1], and [src/late.go] follows."
	retained := retainedFor(draft, false, policycode.InvestHandleNotObserved.String())
	later := citationmd.Options{KnownPath: func(name string) bool { return name == "src/late.go" }}
	if read := ReadCloseoutReport(draft, retained, false, later, nil); len(read.RepairDefects) != 0 {
		t.Fatalf("defects = %+v", read.RepairDefects)
	}
}

// AC-CLO-09: nothing in a refused repair touches the retained draft.
func TestCitationRepairRefusalsAreAtomic(t *testing.T) {
	const draft = "One [read#9:1], two [read#9:2], and [a link](https://example.test/old)."
	retained := retainedFor(draft, false, policycode.InvestHandleNotObserved.String())
	stale := retained
	stale.RepairIDs = map[string]int{"c1": 1, "c2": 1, "c3": 1, "c7": 1}
	for _, tc := range []struct {
		name, raw string
		retained  RetainedCloseout
		reason    RepairDefectReason
		count     int
	}{
		{"unknown target", "[cite: c9 => read#5:1]", retained, RepairUnknownTarget, 1},
		{"stale target", "[cite: c7 => read#5:1]", stale, RepairStaleTarget, 1},
		{"duplicate target", "[cite: c1 => read#5:1]\n[cite: c1 => read#5:2]", retained, RepairDuplicateTarget, 1},
		{"citation for a link", "[cite: c3 => read#5:1]", retained, RepairWrongKind, 1},
		{"link for a citation", "[cite: c1 => <https://example.test/new>]", retained, RepairWrongKind, 1},
		{"one bad target of two applies neither", "[cite: c1 => read#5:1]\n[cite: c9 => read#5:2]", retained, RepairUnknownTarget, 1},
		{"a bag of citations has no mapping", "[read#5:1] [read#5:2]", retained, RepairCitationBag, 1},
		{"a changed conclusion", "One [read#5:1], two [read#5:2], and it was fine.", retained, RepairNothingObserved, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := repair(tc.retained, tc.raw, false)
			if len(read.RepairDefects) != tc.count || read.RepairDefects[0].Reason != tc.reason {
				t.Fatalf("defects = %+v, want %s", read.RepairDefects, tc.reason)
			}
			if read.Draft.Synthesis != draft {
				t.Fatalf("retained draft changed: %q", read.Draft.Synthesis)
			}
		})
	}
}

func TestRepairOutsideACycleIsRefused(t *testing.T) {
	read := ReadCloseoutReport("Done.\n[cite: c1 => read#5:1]", RetainedCloseout{}, false, repairOptions(), nil)
	if len(read.RepairDefects) != 1 || read.RepairDefects[0].Reason != RepairOutsideCycle {
		t.Fatalf("defects = %+v", read.RepairDefects)
	}
}

// AC-CLO-18: the key follows the offending value and reason, so moving a repair to
// another ID is the same offender.
func TestCitationRepairKeyIgnoresChangingIDs(t *testing.T) {
	first := GroundingOffenderKey(policycode.CitationRepairInvalid.String(), CitationRepairRefusalData([]RepairDefect{{Target: "c8", Value: "read#5:1", Reason: RepairUnknownTarget}}))
	second := GroundingOffenderKey(policycode.CitationRepairInvalid.String(), CitationRepairRefusalData([]RepairDefect{{Target: "c9", Value: "read#5:1", Reason: RepairUnknownTarget}}))
	if first != second {
		t.Fatalf("keys differ: %q %q", first, second)
	}
	other := GroundingOffenderKey(policycode.CitationRepairInvalid.String(), CitationRepairRefusalData([]RepairDefect{{Target: "c9", Value: "read#6:1", Reason: RepairUnknownTarget}}))
	if other == first {
		t.Fatalf("a new value must be a new offender: %q", other)
	}
}

func TestRetainedRevisionTracksSourceChanges(t *testing.T) {
	retained := retainedFor("One [read#9:1], two [read#9:2].", false)
	if retained.Revision != 1 || retained.RepairIDs["c2"] != 1 {
		t.Fatalf("retained = %+v", retained)
	}
	retained.Retain(retained.Draft)
	if retained.Revision != 1 {
		t.Fatalf("an unchanged draft is the same revision: %d", retained.Revision)
	}
	next := repair(retained, "One [read#5:1].", false)
	if len(next.RepairDefects) != 1 {
		t.Fatalf("changing text must refuse: %+v", next)
	}
	corrected := repair(retained, "One [read#5:1], two.", false).Draft
	retained.Retain(corrected)
	if retained.Revision != 2 || retained.RepairIDs["c2"] != 1 || retained.RepairIDs["c1"] != 2 {
		t.Fatalf("retained = %+v", retained.RepairIDs)
	}
	read := repair(retained, "[cite: c2 => read#5:2]", false)
	if len(read.RepairDefects) != 1 || read.RepairDefects[0].Reason != RepairStaleTarget {
		t.Fatalf("defects = %+v, want an ID from the older revision to be stale", read.RepairDefects)
	}
}

// AC-CLO-14: a fence alone updates the document, rating included, and keeps the
// narrative and its citations.
func TestDocumentOnlyRepair(t *testing.T) {
	const body = "The answer [read#1:2]."
	content := body + "\n\n```json\n{\"headline\":\"Old\",\"rating\":{\"level\":\"low\",\"why\":\"w\"},\"findings\":[{\"id\":\"f1\",\"title\":\"T\",\"disposition\":\"act\"}]}\n```"
	retained := retainedFor(content, true, policycode.ReportDocumentInvalid.String())
	read := repair(retained, "```json\n{\"headline\":\"New\",\"rating\":{\"level\":\"high\",\"why\":\"better\"},\"findings\":[{\"id\":\"f1\",\"title\":\"T\",\"disposition\":\"held\"}]}\n```", true)
	if len(read.RepairDefects) > 0 || len(read.Unread) > 0 {
		t.Fatalf("read = %+v", read)
	}
	if read.Draft.Synthesis != body || len(read.Draft.CitedEvidence) != 1 {
		t.Fatalf("narrative or citations changed: %+v", read.Draft)
	}
	doc := read.Draft.Document
	if doc.Headline != "New" || doc.Rating.Level != "high" || doc.Findings[0].Disposition != "held" {
		t.Fatalf("document = %+v", doc)
	}
}

func TestDocumentRepairKeepsThePinnedNarrative(t *testing.T) {
	const body = "The answer [read#1:2]."
	retained := retainedFor(body+"\n\n```json\n{\"headline\":\"Old\"}\n```", true, policycode.ReportDocumentInvalid.String())
	read := repair(retained, "A rewritten answer.\n\n```json\n{\"headline\":\"New\"}\n```", true)
	if len(read.RepairDefects) > 0 || read.Draft.Synthesis != body || read.Draft.Document.Headline != "New" {
		t.Fatalf("read = %+v", read)
	}
}

// A citation repair's fence changes finding sources, and no conclusion.
func TestCitationRepairFenceTakesOnlyFindingWhere(t *testing.T) {
	const body = "The answer."
	content := body + "\n\n```json\n{\"headline\":\"Kept\",\"findings\":[{\"id\":\"f1\",\"title\":\"Kept\",\"disposition\":\"act\",\"where\":[{\"evidence\":\"read#9\"}]}]}\n```"
	retained := retainedFor(content, true, policycode.SynthHandleNotInLegs.String())
	read := repair(retained, "```json\n{\"headline\":\"Rewritten\",\"findings\":[{\"id\":\"f1\",\"title\":\"Rewritten\",\"disposition\":\"held\",\"where\":[{\"evidence\":\"read#5\"}]}]}\n```", true)
	doc := read.Draft.Document
	if doc.Headline != "Kept" || doc.Findings[0].Title != "Kept" || doc.Findings[0].Disposition != "act" {
		t.Fatalf("a citation repair rewrote conclusions: %+v", doc)
	}
	if doc.Findings[0].Where[0].Evidence != "read#5" {
		t.Fatalf("where = %+v", doc.Findings[0].Where)
	}
	var owners []string
	for _, occurrence := range read.Draft.Occurrences {
		owners = append(owners, occurrence.Owner+"="+occurrence.Citation.Handle)
	}
	if strings.Join(owners, ",") != "findings[0].where[0]=read#5" {
		t.Fatalf("validation sees %v", owners)
	}
}

func TestRepairedDraftRevalidatesDocumentCitations(t *testing.T) {
	content := "One [read#9:1].\n\n```json\n{\"findings\":[{\"id\":\"f1\",\"title\":\"T\",\"where\":[{\"evidence\":\"read#3\"}]}]}\n```"
	retained := retainedFor(content, true, policycode.SynthHandleNotInLegs.String())
	read := repair(retained, "[cite: c1 => read#5:1]", true)
	if read.Draft.CitationCount() != 2 {
		t.Fatalf("occurrences = %+v", read.Draft.Occurrences)
	}
}

func TestRetainedRetryPreservesMalformedArtifactDiagnostics(t *testing.T) {
	const id1 = "11111111-1111-4111-8111-111111111111"
	const id2 = "22222222-2222-4222-8222-222222222222"

	t.Run("valid artifact plus malformed second artifact refuses with RepairMalformed", func(t *testing.T) {
		retained := retainedFor("Summary.\n\n[artifact:"+id1+"]\n[artifact:"+id2+"]", false)
		read := repair(retained, "[artifact:"+id1+"]\n[artifact:not-a-uuid]", false)
		if len(read.RepairDefects) == 0 || read.RepairDefects[0].Reason != RepairMalformed {
			t.Fatalf("defects = %+v, want RepairMalformed when second artifact is malformed", read.RepairDefects)
		}
	})

	t.Run("valid citation repair plus malformed artifact refuses with RepairMalformed", func(t *testing.T) {
		retained := retainedFor("One [read#9:1].", false)
		read := repair(retained, "[cite: c1 => read#5:1]\n[artifact:not-a-uuid]", false)
		if len(read.RepairDefects) == 0 || read.RepairDefects[0].Reason != RepairMalformed {
			t.Fatalf("defects = %+v, want RepairMalformed when artifact alongside repair is malformed", read.RepairDefects)
		}
	})
}

func TestCitationRepairDirectiveShapeInvariants(t *testing.T) {
	const draft = "One [read#9:1], two [read#9:2]."
	retained := retainedFor(draft, false, policycode.InvestHandleNotObserved.String())
	priorKey := GroundingOffenderKey(policycode.InvestHandleNotObserved.String(), OffenderHintData([]string{"read#9:1"}))

	for _, tc := range []struct {
		name        string
		raw         string
		wantApplied string
		wantReason  RepairDefectReason
		wantValue   string
	}{
		{
			name:        "valid",
			raw:         "[cite: c1 => read#5:1]",
			wantApplied: "One [read#5:1], two [read#9:2].",
		},
		{
			name:       "malformed bad target",
			raw:        "[cite: x1 => read#5:1]",
			wantReason: RepairMalformed,
			wantValue:  "[cite: x1 => read#5:1]",
		},
		{
			name:       "malformed empty value",
			raw:        "[cite: c1 => ]",
			wantReason: RepairMalformed,
			wantValue:  "[cite: c1 => ]",
		},
		{
			name:       "malformed spaced cite",
			raw:        "[cite : c1 => read#5:1]",
			wantReason: RepairMalformed,
			wantValue:  "[cite : c1 => read#5:1]",
		},
		{
			name:       "malformed unterminated",
			raw:        "[cite: c1 => read#5:1",
			wantReason: RepairMalformed,
			wantValue:  "[cite: c1 => read#5:1",
		},
		{
			name:       "malformed non-web url",
			raw:        "[cite: c1 => <ftp://example.test>]",
			wantReason: RepairMalformed,
			wantValue:  "[cite: c1 => <ftp://example.test>]",
		},
		{
			name:       "extra words",
			raw:        "[cite: c1 => read#5:1 extra words]",
			wantReason: RepairMalformed,
			wantValue:  "[cite: c1 => read#5:1 extra words]",
		},
		{
			name:       "valid plus malformed applies neither",
			raw:        "[cite: c1 => read#5:1]\n[cite: c2 => read#5:2 extra words]",
			wantReason: RepairMalformed,
			wantValue:  "[cite: c2 => read#5:2 extra words]",
		},
		{
			name:       "malformed non-repair directive with no usable repair",
			raw:        "[read#0]",
			wantReason: RepairMalformed,
			wantValue:  "[read#0]",
		},
		{
			name:       "unknown target",
			raw:        "[cite: c9 => read#5:1]",
			wantReason: RepairUnknownTarget,
			wantValue:  "read#5:1",
		},
		{
			name:       "duplicate",
			raw:        "[cite: c1 => read#5:1]\n[cite: c1 => read#5:2]",
			wantReason: RepairDuplicateTarget,
			wantValue:  "read#5:2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := repair(retained, tc.raw, false)
			if tc.wantReason == "" {
				if len(read.RepairDefects) != 0 {
					t.Fatalf("defects = %+v, want none", read.RepairDefects)
				}
				if read.Draft.Synthesis != tc.wantApplied {
					t.Fatalf("synthesis = %q, want %q", read.Draft.Synthesis, tc.wantApplied)
				}
				return
			}
			if len(read.RepairDefects) == 0 {
				t.Fatalf("expected repair defect %s, got none (draft=%q)", tc.wantReason, read.Draft.Synthesis)
			}
			got := read.RepairDefects[0]
			if got.Reason != tc.wantReason || got.Value != tc.wantValue {
				t.Fatalf("defect = %+v, want reason=%s value=%q", got, tc.wantReason, tc.wantValue)
			}
			if read.Draft.Synthesis != draft {
				t.Fatalf("retained draft mutated: %q", read.Draft.Synthesis)
			}
			data := CitationRepairRefusalData(read.RepairDefects)
			if sample, _ := data["offenders_sample"].(string); !strings.Contains(sample, tc.wantValue) || !strings.Contains(sample, string(tc.wantReason)) {
				t.Fatalf("offenders_sample = %q, want value %q and reason %q", sample, tc.wantValue, tc.wantReason)
			}
			repairKey := GroundingOffenderKey(policycode.CitationRepairInvalid.String(), data)
			if repairKey == priorKey {
				t.Fatalf("repair refusal key %q collided with prior refusal key %q", repairKey, priorKey)
			}
		})
	}
}

// Taking a rejected link's destination away is a citation change, whichever way the
// answer then shows the address. Every other word stays pinned, and so does an
// address the reader is told to open.
func TestALinkWrittenAsCodeKeepsTheNarrative(t *testing.T) {
	const draft = "Built it. See https://example.test/guide, then open http://localhost:8080."
	for _, tc := range []struct {
		name, draft, raw string
		refused          bool
	}{
		{name: "code", draft: draft, raw: "Built it. See `https://example.test/guide`, then open http://localhost:8080."},
		{name: "both as code", draft: draft, raw: "Built it. See `https://example.test/guide`, then open `http://localhost:8080`."},
		{name: "left out", draft: draft, raw: "Built it. See, then open http://localhost:8080."},
		{name: "label and code", draft: "Built it per [the guide](https://example.test/guide).", raw: "Built it per the guide `https://example.test/guide`."},
		{name: "label alone", draft: "Built it per [the guide](https://example.test/guide).", raw: "Built it per the guide."},
		{name: "another address as code", draft: draft, raw: "Built it. See `https://example.test/other`, then open http://localhost:8080.", refused: true},
		{name: "another port", draft: draft, raw: "Built it. See `https://example.test/guide`, then open http://localhost:9090.", refused: true},
		{name: "a remark before it", draft: draft, raw: "Now as code. Built it. See `https://example.test/guide`, then open http://localhost:8080.", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := repair(retainedFor(tc.draft, false), tc.raw, false)
			if tc.refused {
				if len(got.RepairDefects) != 1 || got.RepairDefects[0].Reason != RepairNothingObserved || got.Draft.Synthesis != tc.draft {
					t.Fatalf("read = %+v, want the retained answer", got)
				}
				return
			}
			if len(got.RepairDefects) > 0 || got.Draft.Synthesis != tc.raw {
				t.Fatalf("defects = %+v, answer %q, want %q", got.RepairDefects, got.Draft.Synthesis, tc.raw)
			}
		})
	}
}
