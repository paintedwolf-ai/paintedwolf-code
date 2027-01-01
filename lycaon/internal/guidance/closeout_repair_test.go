package guidance

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func repairDraft(t *testing.T, markdown string, ev CloseoutEvidence) (CloseoutDraft, DraftCitationResolution) {
	t.Helper()
	draft := ParseCloseoutDraft(markdown, DraftParseOptions(evidence.CitationRoots{}, ev.Ledger))
	return draft, ResolveDraftCitations(evidence.CitationRoots{}, "implement_investigate", draft, ev, nil)
}

func TestCitationRepairNamesRejectedOccurrencesAndOffersExactToolReceipts(t *testing.T) {
	ev := CloseoutEvidence{Ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "command#37", Kind: "command", Shape: evidence.ShapeCommand, SourceTool: "command"},
		{Handle: "git_receipt#1", Kind: "git_receipt", Shape: evidence.ShapeCommand, SourceTool: "git_commit", Path: "data/cards.yaml"},
		{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "unrelated.go"},
	})}
	draft, resolved := repairDraft(t, "The merge is committed [command#37] [git_receipt#7].", ev)
	data := CloseoutRepairHintData(evidence.CitationRoots{}, draft, resolved, ev, []string{"git_receipt#7"})
	targets := data["repair_targets"].([]map[string]any)
	if len(targets) != 1 || targets[0]["id"] != "c2" || targets[0]["token"] != "git_receipt#7" {
		t.Fatalf("targets = %+v, want only the rejected occurrence", targets)
	}
	var choices []citationRepairObservation
	testutil.FailErr(t, "decode repair choices", json.Unmarshal([]byte(data["repair_observations"].(string)), &choices))
	if len(choices) != 1 || choices[0].Evidence != "git_receipt#1" {
		t.Fatalf("repair choices = %+v", choices)
	}
}

// An unverifiable citation names the file to open as a command word, whichever
// attached folder holds it, and names none that cannot be opened.
func TestUnverifiableCitationNamesItsFile(t *testing.T) {
	app, docs := t.TempDir(), t.TempDir()
	for _, file := range []string{filepath.Join(app, "main.go"), filepath.Join(app, "unobserved.go"), filepath.Join(docs, "guide $1.md")} {
		testutil.FailErr(t, "write cited file", os.WriteFile(file, []byte("one\n"), 0o600))
	}
	roots := evidence.CitationRoots{ActiveRootID: "app", ProjectDir: app, Roots: []projectroot.RootRef{
		{ID: "app", Label: "app", Variable: "app", Path: app, IsPrimary: true},
		{ID: "docs", Label: "docs", Variable: "docs_folder", Path: docs},
	}}
	ev := evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "main.go"},
		{Handle: "read#2", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "@docs/guide $1.md"},
		{Handle: "read#3", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "gone.go"},
		{Handle: "command#1", Kind: "command", Shape: evidence.ShapeCommand},
	})
	for name, tc := range map[string]struct {
		citation citationmd.Citation
		want     string
	}{
		"session folder":         {citationmd.Citation{Path: "main.go", Line: 9}, `"$app/main.go"`},
		"other attached folder":  {citationmd.Citation{Path: "@docs/guide $1.md", Line: 9}, `"$docs_folder/guide \$1.md"`},
		"record of a file":       {citationmd.Citation{Handle: "read#1", Line: 9}, `"$app/main.go"`},
		"file that is gone":      {citationmd.Citation{Path: "gone.go", Line: 9}, ""},
		"folder nobody attached": {citationmd.Citation{Path: "@other/main.go", Line: 9}, ""},
		"record of no file":      {citationmd.Citation{Handle: "command#1", Line: 9}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			draft := CloseoutDraft{Occurrences: []DraftOccurrence{{Occurrence: citationmd.Occurrence{Index: 1, Citation: &tc.citation}, Owner: DraftFieldSynthesis}}}
			resolved := DraftCitationResolution{Occurrences: []OccurrenceResolution{{OccurrenceIndex: 1, Outcome: CitationUnverifiable}}}
			got, _ := CloseoutRepairHintData(roots, draft, resolved, CloseoutEvidence{Ledger: ev}, nil)["citation_file"].(string)
			if got != tc.want {
				t.Fatalf("file = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("mixed draft picks first eligible unverifiable file and skips unobserved/missing", func(t *testing.T) {
		cUnobserved := citationmd.Citation{Path: "unobserved.go", Line: 1}
		cMissing := citationmd.Citation{Path: "gone.go", Line: 9}
		cFirst := citationmd.Citation{Path: "main.go", Line: 9}
		cSecond := citationmd.Citation{Path: "@docs/guide $1.md", Line: 9}
		draft := CloseoutDraft{Occurrences: []DraftOccurrence{
			{Occurrence: citationmd.Occurrence{Index: 1, Citation: &cUnobserved}, Owner: DraftFieldSynthesis},
			{Occurrence: citationmd.Occurrence{Index: 2, Citation: &cMissing}, Owner: DraftFieldSynthesis},
			{Occurrence: citationmd.Occurrence{Index: 3, Citation: &cFirst}, Owner: DraftFieldSynthesis},
			{Occurrence: citationmd.Occurrence{Index: 4, Citation: &cSecond}, Owner: DraftFieldSynthesis},
		}}
		resolved := DraftCitationResolution{Occurrences: []OccurrenceResolution{
			{OccurrenceIndex: 1, Outcome: CitationNotObserved},
			{OccurrenceIndex: 2, Outcome: CitationUnverifiable},
			{OccurrenceIndex: 3, Outcome: CitationUnverifiable},
			{OccurrenceIndex: 4, Outcome: CitationUnverifiable},
		}}
		got, _ := CloseoutRepairHintData(roots, draft, resolved, CloseoutEvidence{Ledger: ev}, nil)["citation_file"].(string)
		if got != `"$app/main.go"` {
			t.Fatalf("mixed draft citation_file = %q, want %q", got, `"$app/main.go"`)
		}
	})
	t.Run("unobserved existing file alone yields no citation_file", func(t *testing.T) {
		cUnobserved := citationmd.Citation{Path: "unobserved.go", Line: 1}
		draft := CloseoutDraft{Occurrences: []DraftOccurrence{
			{Occurrence: citationmd.Occurrence{Index: 1, Citation: &cUnobserved}, Owner: DraftFieldSynthesis},
		}}
		resolved := DraftCitationResolution{Occurrences: []OccurrenceResolution{
			{OccurrenceIndex: 1, Outcome: CitationNotObserved},
		}}
		if got, _ := CloseoutRepairHintData(roots, draft, resolved, CloseoutEvidence{Ledger: ev}, nil)["citation_file"].(string); got != "" {
			t.Fatalf("unobserved-only citation_file = %q, want empty", got)
		}
	})
}

func TestHistoricalCitationKeepsExactObservationAndNamespace(t *testing.T) {
	old := evidence.Record{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "data/cards.yaml", Body: []string{"1|<<<<<<< HEAD"}, LineRanges: []evidence.LineRange{{Start: 1, End: 1}}, SupersededBy: "read#2"}
	current := evidence.Record{Handle: "read#2", Kind: "read", Shape: evidence.ShapeFileRegion, Path: old.Path, Body: []string{"1|resolved cards"}, LineRanges: old.LineRanges}
	ev := evidence.NamespaceLedger(evidence.AssembleLedger([]evidence.Record{old, current}), "worker")
	if ev.Handles["worker:read#1"].SupersededBy != "worker:read#2" {
		t.Fatal("replacement escaped worker namespace")
	}
	if got := ev.ByPath[old.Path]; len(got) != 1 || got[0] != "worker:read#2" {
		t.Fatalf("unqualified path includes stale observations: %v", got)
	}
	for _, tc := range []struct {
		name, handle, excerpt string
		want                  string
	}{
		{"historical", "worker:read#1", "<<<<<<< HEAD", ""},
		{"current", "worker:read#2", "resolved cards", ""},
		{"paraphrase", "worker:read#1", "the earlier merge-conflict marker", policycode.InvestCitationUnverifiable.String()},
		{"contradiction", "worker:read#1", "resolved cards", policycode.InvestCitationUnverifiable.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := CoordinatorCompletionReport{Synthesis: "File observation.", CitedEvidence: []CoordinatorCitedEvidence{{Evidence: tc.handle, Path: old.Path, Line: 1, Excerpt: tc.excerpt}}}
			eval := EvaluateCloseoutCitations(evidence.CitationRoots{}, "implement_investigate", report, CloseoutEvidence{Ledger: ev})
			if eval.Code != tc.want {
				t.Fatalf("evaluation = %+v want %q", eval, tc.want)
			}
		})
	}
}

func TestRetainedFallbackKeepsResolvableCitationsAndNeverAddsUnrelatedOnes(t *testing.T) {
	ev := CloseoutEvidence{Ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "command#1", Kind: "command", Shape: evidence.ShapeCommand},
		{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "unrelated.go"},
	})}
	draft, _ := repairDraft(t, "Original report [command#1] [read#9].", ev)
	result, grounding := AssembleRetainedCloseout(evidence.CitationRoots{}, "implement_investigate", ev, draft, nil, policycode.InvestHandleNotObserved.String(), 3)
	if result.Synthesis != "Original report." || len(result.CitedEvidence) != 1 || result.CitedEvidence[0].Evidence != "command#1" {
		t.Fatalf("fallback = %+v", result)
	}
	if grounding.Traced || !grounding.HostAssembled || grounding.RetryCount != 3 || grounding.HintCode != policycode.InvestHandleNotObserved.String() {
		t.Fatalf("fallback audit = %+v", grounding)
	}
	for _, citation := range grounding.CitedEvidence {
		if strings.Contains(citation.Path, "unrelated") {
			t.Fatal("fallback invented supporting references")
		}
	}
}

func TestRepairsReportDocumentFollowsTheCycleCodes(t *testing.T) {
	if !RepairsReportDocument([]string{"SYNTH_HANDLE_NOT_IN_LEGS", policycode.ReportInventoryUnaccounted.String()}) || RepairsReportDocument([]string{"SYNTH_HANDLE_NOT_IN_LEGS"}) {
		t.Fatal("document repair must follow the rejection codes on the cycle")
	}
	if PresentationObservation(policycode.PresentMarkdownEmbed.String()) == "" || PresentationObservation(policycode.PresentImageUnobserved.String()) == "" || PresentationObservation("SYNTH_HANDLE_NOT_IN_LEGS") != "" {
		t.Fatal("presentation codes are the two image refusals")
	}
}

// A presentation refusal asks for the answer back, so its retry replaces the pinned
// narrative, which any other refusal keeps. Citations in it are read fresh.
func TestPresentationRepairReplacesThePinnedBody(t *testing.T) {
	const origArtifact = "33333333-3333-3333-3333-333333333333"
	const retryArtifact = "44444444-4444-4444-4444-444444444444"
	ev := CloseoutEvidence{Ledger: evidence.AssembleLedger([]evidence.Record{{Handle: "command#1", Kind: "command", Shape: evidence.ShapeCommand}})}
	opts := DraftParseOptions(evidence.CitationRoots{}, ev.Ledger)
	first, _ := repairDraft(t, "![x](https://placeholder.example/1.png)\n\nOriginal [command#1].\n[artifact:"+origArtifact+"]", ev)
	first.Document = &WorkflowRunReportDocument{Headline: "Original headline"}
	for _, tc := range []struct {
		name, reply   string
		bodyRepair    bool
		want          string
		reason        RepairDefectReason
		wantArtifacts []string
	}{
		{name: "the retry replaces the body", reply: "Described instead [command#1].", bodyRepair: true, want: "Described instead [command#1]"},
		{name: "artifacts are the retry's own", reply: "Described.\n[artifact:" + retryArtifact + "]", bodyRepair: true, want: "Described.", wantArtifacts: []string{retryArtifact}},
		{name: "a stray repair directive is refused", reply: "Described.\n[cite: c1 => command#1]", bodyRepair: true, want: "Original [command#1]", reason: RepairOutsideCycle, wantArtifacts: []string{origArtifact}},
		{name: "nothing to read keeps the refused body", reply: "[artifact:" + retryArtifact + "]", bodyRepair: true, want: "Original [command#1]", wantArtifacts: []string{retryArtifact}},
		{name: "other words that cite nothing are refused on any other refusal", reply: "Described instead.", want: "Original [command#1]", reason: RepairNothingObserved, wantArtifacts: []string{origArtifact}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retained := RetainedCloseout{Active: true, BodyRepair: tc.bodyRepair}
			retained.Retain(first)
			read := ReadCloseoutReport(tc.reply, retained, false, opts, nil)
			if !strings.Contains(read.Draft.Synthesis, tc.want) {
				t.Fatalf("draft = %q, want %q", read.Draft.Synthesis, tc.want)
			}
			if tc.reason == "" && len(read.RepairDefects) != 0 {
				t.Fatalf("defects = %+v", read.RepairDefects)
			}
			if tc.reason != "" && (len(read.RepairDefects) == 0 || read.RepairDefects[0].Reason != tc.reason) {
				t.Fatalf("defects = %+v, want %s", read.RepairDefects, tc.reason)
			}
			if !slices.Equal(read.Draft.ArtifactIDs, tc.wantArtifacts) {
				t.Fatalf("artifacts = %v, want %v", read.Draft.ArtifactIDs, tc.wantArtifacts)
			}
			if read.Draft.Document == nil || read.Draft.Document.Headline != "Original headline" {
				t.Fatalf("a body repair must keep the document: %+v", read.Draft.Document)
			}
		})
	}
}

func TestURLRepairKeepsObservedURLsWithoutMarkingMissingURLsMatched(t *testing.T) {
	const observed = "https://example.com/"
	const missing = "https://citation-fixture.invalid/not-observed"
	ev := CloseoutEvidence{Ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "web#1", Kind: "web", Shape: evidence.ShapeURL, SourceTool: "fetch_url", URL: observed},
	})}
	roots := evidence.CitationRoots{}
	draft, resolved := repairDraft(t, "The [docs]("+observed+") and the [spec]("+missing+").", ev)
	eval := EvaluateDraftCitations(draft, resolved)
	if eval.Code != policycode.InvestUrlNotObserved.String() || len(eval.UnobservedURLs) != 1 || eval.UnobservedURLs[0] != missing {
		t.Fatalf("URL evaluation = %+v", eval)
	}
	g := BuildCloseoutCitationGrounding(roots, "implement_investigate", draft.Report(), ev, eval)
	if g == nil || g.Traced {
		t.Fatalf("unobserved URL was traced: %+v", g)
	}
	for _, check := range g.Checks {
		for _, token := range check.Matched {
			if token == missing {
				t.Fatalf("unobserved URL was marked matched: %+v", check)
			}
		}
	}
	targets := CloseoutRepairHintData(roots, draft, resolved, ev, eval.Offenders)["repair_targets"].([]map[string]any)
	if len(targets) != 1 || targets[0]["id"] != "c2" || targets[0]["web_link"] != true {
		t.Fatalf("targets = %+v", targets)
	}
	fallback, grounding := AssembleRetainedCloseout(roots, "implement_investigate", ev, draft, nil, eval.Code, 3)
	if len(fallback.CitedURLs) != 1 || fallback.CitedURLs[0] != observed || grounding.Traced || !grounding.HostAssembled {
		t.Fatalf("URL fallback = %+v, grounding = %+v", fallback, grounding)
	}
	// AC-CLO-11: the unobserved link keeps its label, not its destination.
	if strings.Contains(fallback.Synthesis, missing) || !strings.Contains(fallback.Synthesis, "the spec.") {
		t.Fatalf("fallback display = %q", fallback.Synthesis)
	}
	if !strings.Contains(fallback.Synthesis, "[docs]("+observed+")") {
		t.Fatalf("observed link lost: %q", fallback.Synthesis)
	}
}

func TestExhaustedCitationRepairAttachesObservedSourcesWhenNoneRemain(t *testing.T) {
	ev := CloseoutEvidence{Ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "observed.go", Body: []string{"package observed"}},
	})}
	draft, _ := repairDraft(t, "The package was inspected [read#999].", ev)
	draft.setDocument(&WorkflowRunReportDocument{Headline: "Package overview"})
	report, grounding := AssembleRetainedCloseout(evidence.CitationRoots{}, "implement_investigate", ev, draft, nil, policycode.InvestHandleNotObserved.String(), 3)
	if report.Synthesis != "The package was inspected." || report.Headline != "Package overview" {
		t.Fatalf("fallback changed the answer: %+v", report)
	}
	if grounding == nil || !grounding.HostAssembled || grounding.Traced || grounding.RetryCount != 3 || grounding.HintCode != policycode.InvestHandleNotObserved.String() {
		t.Fatalf("fallback lost its provenance or repair outcome: %+v", grounding)
	}
	if len(grounding.CitedEvidence) != 1 || grounding.CitedEvidence[0].Handle != "read#1" {
		t.Fatalf("fallback did not expose the recorded source: %+v", grounding.CitedEvidence)
	}
	if len(grounding.Checks) == 0 || grounding.Checks[0].Status != "failed" {
		t.Fatalf("fallback lost the rejected reference check: %+v", grounding.Checks)
	}
}

func TestCitationRepairUnknownReferenceOffersBoundedCurrentChoices(t *testing.T) {
	for count := 0; count <= citationRepairSampleCap+2; count++ {
		for _, namespace := range []string{"", "worker"} {
			t.Run(fmt.Sprintf("%d/%s", count, namespace), func(t *testing.T) {
				records := []evidence.Record{{Handle: "read#1", Kind: "read", Path: "old.go", SupersededBy: "read#2"}}
				for i := 0; i < count; i++ {
					records = append(records, evidence.Record{Handle: fmt.Sprintf("read#%d", i+2), Kind: "read", SourceTool: "read", Path: fmt.Sprintf("file%d.go", i)})
				}
				records = append(records, evidence.Record{Handle: "gate#1", GateType: "review"})
				ledger := evidence.AssembleLedger(records)
				if namespace != "" {
					ledger = evidence.NamespaceLedger(ledger, namespace)
				}
				before, err := json.Marshal(ledger)
				testutil.FailErr(t, "snapshot ledger", err)
				rejected := []CoordinatorCitedEvidence{{Evidence: "file.go:4"}, {Evidence: "unknown#1"}}
				choices := citationRepairObservations(evidence.CitationRoots{}, ledger, rejected)
				want := min(count, citationRepairSampleCap)
				if len(choices) != want {
					t.Fatalf("choices = %+v, want %d", choices, want)
				}
				seen := map[string]bool{}
				for i, choice := range choices {
					wantHandle := fmt.Sprintf("read#%d", count+1-i)
					if namespace != "" {
						wantHandle = namespace + ":" + wantHandle
					}
					if choice.Evidence != wantHandle {
						t.Fatalf("choice %d = %q, want newest current observation %q", i, choice.Evidence, wantHandle)
					}
					rec, ok := evidence.ResolveHandle(ledger, choice.Evidence)
					if !ok || rec.IsGate() || rec.SupersededBy != "" || seen[choice.Evidence] || choice.Path != rec.Path || choice.Tool != rec.SourceTool {
						t.Fatalf("invalid choice: %+v, record: %+v", choice, rec)
					}
					seen[choice.Evidence] = true
				}
				if again := citationRepairObservations(evidence.CitationRoots{}, ledger, rejected); !reflect.DeepEqual(choices, again) {
					t.Fatalf("unstable choices: %+v then %+v", choices, again)
				}
				if choices := citationRepairObservations(evidence.CitationRoots{}, ledger, nil); len(choices) != 0 {
					t.Fatalf("offered choices without a rejected citation: %+v", choices)
				}
				after, err := json.Marshal(ledger)
				testutil.FailErr(t, "snapshot ledger after choices", err)
				if string(before) != string(after) {
					t.Fatal("repair choices mutated the evidence ledger")
				}
			})
		}
	}
}

// Decision 006: a coordinate needs line facts, so the choices say which records have
// them, and the bare handle stays usable on the rest.
func TestCitationRepairChoicesShowUsableCoordinates(t *testing.T) {
	ledger := evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, SourceTool: "read", Path: "a.go", LineRanges: []evidence.LineRange{{Start: 1, End: 5}, {Start: 9, End: 9}}},
		{Handle: "command#1", Kind: "command", Shape: evidence.ShapeCommand, SourceTool: "command"},
	})
	choices := citationRepairObservations(evidence.CitationRoots{}, ledger, []CoordinatorCitedEvidence{{Evidence: "missing#1"}})
	lines := map[string]string{}
	for _, choice := range choices {
		lines[choice.Evidence] = choice.Lines
	}
	if lines["read#1"] != "1-5,9-9" {
		t.Fatalf("read#1 lines = %q", lines["read#1"])
	}
	if got, ok := lines["command#1"]; !ok || got != "" {
		t.Fatalf("command#1 = %q present=%v, want a choice with no coordinate", got, ok)
	}
}

func TestCitationRepairOffersBareHandleForHandleOnlyObservations(t *testing.T) {
	ev := CloseoutEvidence{Ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "command#1", Kind: "command", Shape: evidence.ShapeCommand, SourceTool: "command"},
		{Handle: "command#2", Kind: "command", Shape: evidence.ShapeCommand, SourceTool: "command"},
	})}
	for _, tc := range []struct {
		name     string
		markdown string
		wantTok  string
		wantUse  any
	}{
		{
			name:     "path_coordinate_with_only_command_handles",
			markdown: "Verified unit tests [tests/test_game.py:1].",
			wantTok:  "tests/test_game.py:1",
			wantUse:  nil,
		},
		{
			name:     "handle_coordinate_on_command_record",
			markdown: "Verified unit tests [command#1:5].",
			wantTok:  "command#1:5",
			wantUse:  "command#1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draft, resolved := repairDraft(t, tc.markdown, ev)
			data := CloseoutRepairHintData(evidence.CitationRoots{}, draft, resolved, ev, []string{tc.wantTok})
			targets := data["repair_targets"].([]map[string]any)
			if len(targets) != 1 {
				t.Fatalf("targets = %+v, want 1 target", targets)
			}
			if got := targets[0]["use"]; got != tc.wantUse {
				t.Fatalf("target use = %v, want %v (target=%+v)", got, tc.wantUse, targets[0])
			}
			if got := targets[0]["worker_output"]; tc.wantUse != nil && got != false {
				t.Fatalf("target worker_output = %v, want false", got)
			}
		})
	}
}
