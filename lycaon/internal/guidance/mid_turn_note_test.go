package guidance_test

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const midTurnArtifact = "11111111-1111-4111-8111-111111111111"

// midTurnLedger holds one read, one accepted dispatch, one survey and one
// command receipt, as a coordinator's ledger would.
func midTurnLedger() guidance.CloseoutEvidence {
	return guidance.CloseoutEvidence{Ledger: evidence.AssembleLedger([]evidence.Record{
		{Handle: "read#3", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go", LineRanges: []evidence.LineRange{{Start: 40, End: 50}}, Body: []string{"line"}},
		{Handle: "task#1", Kind: "task", Shape: evidence.ShapeStructuredEvent, Body: []string{`{"job_id":"w1","status":"enqueued"}`}},
		{Handle: "list#2", Kind: "list", Shape: evidence.ShapeFileRegion, Survey: true, Path: "internal"},
		{Handle: "command#4", Kind: "command", Shape: evidence.ShapeCommand, Body: []string{"ok"}},
	})}
}

// AC-MID-06, MC-INV-07: a progress note keeps the handle of what it cited, so its
// evidence kind stays what the receipt proves rather than a file read.
func TestProgressNotesKeepTheirReceiptHandle(t *testing.T) {
	t.Parallel()
	for text, handle := range map[string]string{
		"Dispatched the worker [task#1].": "task#1",
		"The package exists [list#2].":    "list#2",
		"Tests ran [command#4].":          "command#4",
	} {
		audit := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{Text: text, Evidence: midTurnLedger(), CitationsRequired: true})
		if audit.Outcome != guidance.MidTurnPublish || audit.Grounding == nil || len(audit.Grounding.CitedEvidence) != 1 || audit.Grounding.CitedEvidence[0].Handle != handle {
			t.Errorf("%q: outcome %v grounding %+v, want %s", text, audit.Outcome, audit.Grounding, handle)
		}
	}
}

func TestPathlessNotePresentationRemovesHandlesAndKeepsFileLinks(t *testing.T) {
	t.Parallel()
	got := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{
		Text:     "Results (reported by [command#4, task#1]) refer to [read#3:42].",
		Evidence: midTurnLedger(), CitationsRequired: true,
	})
	if got.Outcome != guidance.MidTurnPublish {
		t.Fatalf("outcome = %v, want %v", got.Outcome, guidance.MidTurnPublish)
	}
	if got.Content != "Results (reported by) refer to [a.go:42](a.go#L42)." {
		t.Fatalf("note = %q", got.Content)
	}
	if got.Grounding == nil {
		t.Fatal("grounding = nil")
	}
	for _, handle := range []string{"command#4", "task#1", "read#3"} {
		if !slices.ContainsFunc(got.Grounding.CitedEvidence, func(c api.CitationGroundingCitedEvidence) bool {
			return c.Handle == handle
		}) {
			t.Errorf("cited evidence %+v missing %s", got.Grounding.CitedEvidence, handle)
		}
	}
}

func catalogPathlessKinds(t *testing.T) ([]string, map[string]string) {
	t.Helper()
	binding, err := evidence.LoadBinding()
	testutil.FailErr(t, "load evidence binding", err)
	shapes := binding.KindShapeMap()
	var kinds []string
	for kind, shape := range shapes {
		if shape != evidence.ShapeFileRegion {
			kinds = append(kinds, kind)
		}
	}
	sort.Strings(kinds)
	if len(kinds) == 0 {
		t.Fatal("evidence-kinds.yaml declared no pathless kinds")
	}
	return kinds, shapes
}

func pathlessCatalogEvidence(kinds []string, shapes map[string]string) guidance.CloseoutEvidence {
	records := make([]evidence.Record, 0, len(kinds)+3)
	for _, kind := range kinds {
		rec := evidence.Record{Handle: kind + "#1", Kind: kind, Shape: shapes[kind], Body: []string{"ok"}}
		if shapes[kind] == evidence.ShapeURL {
			rec.URL = "https://example.test/spec"
		}
		records = append(records, rec)
	}
	records = append(records,
		evidence.Record{Handle: "read#3", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go", LineRanges: []evidence.LineRange{{Start: 40, End: 50}}, Body: []string{"line"}},
		evidence.Record{Handle: "list#2", Kind: "list", Shape: evidence.ShapeFileRegion, Survey: true, Path: "internal"},
		evidence.Record{Handle: "task#2", Kind: "task", Shape: evidence.ShapeStructuredEvent, Body: []string{`{"job_id":"w2","status":"enqueued"}`}},
	)
	return guidance.CloseoutEvidence{Ledger: evidence.AssembleLedger(records)}
}

// I1: every pathless evidence kind in evidence-kinds.yaml is removed from note
// prose while staying listed in grounding.
func TestPathlessEvidenceKindsPresentAsPlainProse(t *testing.T) {
	t.Parallel()
	kinds, shapes := catalogPathlessKinds(t)
	ev := pathlessCatalogEvidence(kinds, shapes)
	pairs := [][2]string{
		{"Tests ran", "Next check starts now."},
		{"All API behavior verified", "Now a UI capture of the running app."},
		{"Retrying the checkout through the UI", "Checking the first row."},
	}
	for _, kind := range kinds {
		handle := kind + "#1"
		for _, pair := range pairs {
			before, after := pair[0], pair[1]
			cases := []struct {
				label string
				text  string
				want  string
			}{
				{"mid-sentence", before + " [" + handle + "] " + after, before + " " + after},
				{"period and continuation", before + " [" + handle + "]. " + after, before + ". " + after},
				{"trailing period", before + " [" + handle + "].", before + "."},
				{"parentheses", before + " (from [" + handle + "]) " + after, before + " (from) " + after},
				{"group with pathless", before + " [" + handle + ", task#2]. " + after, before + ". " + after},
				{"group with file", before + " [" + handle + ", read#3:42]. " + after, before + " [a.go:42](a.go#L42). " + after},
			}
			for _, tc := range cases {
				audit := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{
					Text: tc.text, SurfaceID: "implement_routing", Evidence: ev, CitationsRequired: true,
				})
				if audit.Outcome != guidance.MidTurnPublish {
					t.Fatalf("%s (%s): outcome = %v (code=%q), want %v", handle, tc.label, audit.Outcome, audit.Code, guidance.MidTurnPublish)
				}
				if audit.Content != tc.want {
					t.Fatalf("%s (%s): content = %q, want %q", handle, tc.label, audit.Content, tc.want)
				}
				if audit.Grounding == nil || !slices.ContainsFunc(audit.Grounding.CitedEvidence, func(c api.CitationGroundingCitedEvidence) bool {
					return c.Handle == handle
				}) {
					t.Fatalf("%s (%s): grounding %+v does not cite %s", handle, tc.label, audit.Grounding, handle)
				}
			}
		}
	}
}

// I2: for any draft and evidence, a mid-turn note publishes the exact same text
// that PresentCloseoutMarkdown produces for a closeout.
func TestMidTurnNoteMatchesCloseoutPresentation(t *testing.T) {
	t.Parallel()
	kinds, shapes := catalogPathlessKinds(t)
	ev := pathlessCatalogEvidence(kinds, shapes)
	presentable := []string{midTurnArtifact}
	roots := evidence.CitationRoots{}

	drafts := []string{
		"The timeout is set in [read#3:42].",
		"Results (reported by [command#1, task#2]) refer to [read#3:42].",
		"Per [spec](https://example.test/spec) and [command#1].",
		"Use `[command#1]` as syntax [read#3:42].",
		"Fixed [command#1].\n",
		"Capture ready [page#1] [artifact:" + midTurnArtifact + "].",
		"[task#1]",
		"```\n[command#1]\n```\n\nFinished [command#1].",
		"App and double-click starter written [command#1]. Now start the server and exercise it, then capture the UI.",
		"The checkout flow works through the real UI — MIC-01 now shows \"OUT — Dana\" [page#1]. Let me reset the state to a clean slate and finish.",
	}
	for _, kind := range kinds {
		h := kind + "#1"
		drafts = append(drafts,
			"Completed step ["+h+"].",
			"Completed step ["+h+"] and verified [read#3:42].",
			"Checked (via ["+h+", task#2]) before moving on.",
		)
	}

	for _, text := range drafts {
		audit := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{
			Text: text, Roots: roots, SurfaceID: "implement_routing", Evidence: ev,
			CitationsRequired: true, Presentable: presentable,
		})
		parsed := guidance.ParseCloseoutDraft(text, guidance.DraftParseOptions(roots, ev.Ledger))
		resolved := guidance.ResolveDraftCitations(roots, "implement_routing", parsed, ev, presentable)
		closeout := strings.TrimSpace(guidance.PresentCloseoutMarkdown(parsed, resolved))

		if closeout == "" && len(parsed.ArtifactIDs) == 0 {
			if audit.Outcome != guidance.MidTurnSilent || audit.Content != "" {
				t.Fatalf("%q: outcome=%v content=%q, want silent empty", text, audit.Outcome, audit.Content)
			}
			continue
		}
		if audit.Outcome != guidance.MidTurnPublish {
			t.Fatalf("%q: outcome=%v code=%q, want publish", text, audit.Outcome, audit.Code)
		}
		if audit.Content != closeout {
			t.Fatalf("%q:\n  note:     %q\n  closeout: %q", text, audit.Content, closeout)
		}
	}
}

func TestAuditMidTurnNote(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("Worker one finished its survey. ", 40) + "\n\n" + strings.Repeat("Worker two is still running. ", 40)
	empty := guidance.CloseoutEvidence{Ledger: evidence.InitLedger()}
	for _, tc := range []struct {
		name        string
		text        string
		ev          guidance.CloseoutEvidence
		required    bool
		presentable []string
		want        guidance.MidTurnOutcome
		code        string
		friction    bool
		contains    string
		absent      string
		traced      bool
		optional    bool
	}{
		{name: "AC-MID-01 pre-evidence update publishes as evidence-optional", text: "I'll inspect the parser.", ev: empty, want: guidance.MidTurnPublish, contains: "inspect the parser", traced: true, optional: true},
		{name: "AC-MID-02 pending handle is rejected even before evidence", text: "Started [task#1].", ev: empty, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteHandleUnground.String(), friction: true},
		{name: "AC-MID-03 cited update publishes without its marker", text: "The timeout is set in [read#3:42]. Checking callers.", ev: midTurnLedger(), required: true, want: guidance.MidTurnPublish, contains: "Checking callers", absent: "read#3", traced: true},
		{name: "AC-MID-04 uncited after observations withholds", text: "Still looking.", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteUngrounded.String()},
		{name: "AC-MID-05 invalid citation withholds and charges", text: "See [read#99:1].", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteHandleUnground.String(), friction: true},
		{name: "a range keeps only the lines its read showed", text: "See [read#3:42-99].", ev: midTurnLedger(), required: true, want: guidance.MidTurnPublish, contains: "L42-L50", traced: true},
		{name: "AC-MID-06 dispatch receipt after reads, no length cap", text: "Dispatched the worker [task#1].\n\n" + long, ev: midTurnLedger(), required: true, want: guidance.MidTurnPublish, contains: "Dispatched the worker.", traced: true},
		{name: "words beside a handle stay text", text: "The worker reported back [task#1 round 4].", ev: midTurnLedger(), required: true, want: guidance.MidTurnPublish, contains: "reported back round 4.", absent: "task#1", traced: true},
		{name: "words beside a handle do not make it resolve", text: "The worker reported back [task#9 round 4].", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteHandleUnground.String(), friction: true},
		{name: "AC-MID-06 survey handle keeps existence semantics", text: "The package exists [list#2].", ev: midTurnLedger(), required: true, want: guidance.MidTurnPublish, traced: true},
		{name: "AC-MID-06 command receipt", text: "Tests ran [command#4].", ev: midTurnLedger(), required: true, want: guidance.MidTurnPublish, traced: true},
		{name: "AC-MID-12 unknown artifact withholds without friction", text: "Screenshot [read#3:42] [artifact:" + midTurnArtifact + "].", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteArtifactUnknown.String()},
		{name: "presentable artifact publishes with its citation", text: "Screenshot [read#3:42] [artifact:" + midTurnArtifact + "].", ev: midTurnLedger(), required: true, presentable: []string{midTurnArtifact}, want: guidance.MidTurnPublish, traced: true},
		{name: "artifact alone does not satisfy a citation requirement", text: "[artifact:" + midTurnArtifact + "]", ev: midTurnLedger(), required: true, presentable: []string{midTurnArtifact}, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteUngrounded.String()},
		{name: "artifact alone publishes before evidence", text: "[artifact:" + midTurnArtifact + "]", ev: empty, presentable: []string{midTurnArtifact}, want: guidance.MidTurnPublish, traced: true, optional: true},
		{name: "malformed node withholds without friction", text: "Range [read#3:9-2] is odd.", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteInvalidSyntax.String()},
		{name: "repair directive has no meaning here", text: "Fixed [cite: c1 => read#3:42].", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteInvalidSyntax.String()},
		{name: "embedded artifact image withholds", text: "Look [read#3:42] ![shot](" + midTurnArtifact + ").", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteMarkdownEmbed.String()},
		{name: "literal embed example stays allowed", text: "Syntax is `![shot](" + midTurnArtifact + ")` [read#3:42].", ev: midTurnLedger(), required: true, want: guidance.MidTurnPublish, contains: "![shot]", traced: true},
		{name: "literal citation example is not a citation", text: "The form is `[read#99]`.", ev: empty, want: guidance.MidTurnPublish, contains: "[read#99]", traced: true, optional: true},
		{name: "pathless citation alone says nothing", text: "[task#1]", ev: midTurnLedger(), required: true, want: guidance.MidTurnSilent},
		{name: "a dispatch receipt has no line to cite", text: "Started [task#1:1].", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteHandleUnground.String(), friction: true},
		{name: "a command receipt has no line to cite", text: "Ran [command#4:2].", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteHandleUnground.String(), friction: true},
		{name: "a survey record has no line to cite", text: "Exists [list#2:3].", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteHandleUnground.String(), friction: true},
		{name: "a line the read did not cover", text: "See [read#3:999].", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteHandleUnground.String(), friction: true},
		{name: "an unregistered kind is prose, not an invalid citation", text: "Linked to [pr#123] [read#3:42].", ev: midTurnLedger(), required: true, want: guidance.MidTurnPublish, contains: "[pr#123]", traced: true},
		{name: "an unregistered kind alone is uncited, not invalid", text: "Linked to [pr#123].", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteUngrounded.String()},
		{name: "prose brackets are not attempts", text: "Use [and/or] as needed [read#3:42].", ev: midTurnLedger(), required: true, want: guidance.MidTurnPublish, contains: "[and/or]", traced: true},
		{name: "AC-MID-12 unobserved image withholds without friction", text: "Screenshot [read#3:42] ![shot](https://placeholder.example/1.png).", ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteImageUnobserved.String()},
		{name: "unobserved image withholds before evidence too", text: "Plan ![shot](https://placeholder.example/1.png).", ev: empty, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteImageUnobserved.String()},
		{name: "literal image example stays allowed", text: "Syntax is `![shot](https://placeholder.example/1.png)` [read#3:42].", ev: midTurnLedger(), required: true, want: guidance.MidTurnPublish, contains: "![shot]", traced: true},
		{name: "bare retired tool JSON is not an update", text: `{"name":"surface_note","arguments":{"summary":"Done."}}`, ev: empty, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteInvalidSyntax.String()},
		{name: "bare report JSON is not an update", text: `{"synthesis":"Done."}`, ev: midTurnLedger(), required: true, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteInvalidSyntax.String()},
		{name: "fenced JSON is literal text", text: "```json\n{\"a\":1}\n```", ev: empty, want: guidance.MidTurnPublish, contains: "{\"a\":1}", traced: true, optional: true},
		{name: "unobserved URL before evidence", text: "See [RFC](https://example.test/spec).", ev: empty, want: guidance.MidTurnWithhold, code: policycode.MidTurnNoteUrlOnlyUnground.String(), friction: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{
				Text: tc.text, SurfaceID: "implement_routing", Evidence: tc.ev,
				CitationsRequired: tc.required, Presentable: tc.presentable, RecentHandles: []string{"task#1"},
			})
			if got.Outcome != tc.want || got.Code != tc.code {
				t.Fatalf("audit = %+v, want %s %q", got, tc.want, tc.code)
			}
			gc := oar.NewGuardContext()
			gc.ObservationData = got.Data
			if _, err := oar.ProjectActivation(gc); err != nil {
				t.Fatalf("diagnostic projection for %v: %v", got.Code, err)
			}
			if guidance.MidTurnNoteChargesFriction(got.Code) != tc.friction {
				t.Fatalf("friction for %q, want %v", got.Code, tc.friction)
			}
			if tc.contains != "" && !strings.Contains(got.Content, tc.contains) {
				t.Fatalf("content %q lacks %q", got.Content, tc.contains)
			}
			if tc.absent != "" && strings.Contains(got.Content, tc.absent) {
				t.Fatalf("content %q still shows %q", got.Content, tc.absent)
			}
			if tc.want != guidance.MidTurnPublish {
				return
			}
			if got.Grounding == nil || got.Grounding.Traced != tc.traced || got.Grounding.EvidenceOptional != tc.optional {
				t.Fatalf("grounding = %+v, want traced=%v optional=%v", got.Grounding, tc.traced, tc.optional)
			}
		})
	}
}

// A withheld notice must offer something citable, or recovery is impossible.
func TestMidTurnWithheldDataLeadsWithThisRequestsHandles(t *testing.T) {
	t.Parallel()
	got := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{
		Text: "Waiting on the worker [read#99].", Evidence: midTurnLedger(), CitationsRequired: true, RecentHandles: []string{"task#1", "read#3"},
	})
	if sample, _ := got.Data["observed_handles_sample"].(string); !strings.HasPrefix(sample, "task#1") {
		t.Fatalf("handle sample = %q", sample)
	}
}

func TestIntentWindowObservations(t *testing.T) {
	t.Parallel()
	user := api.Message{Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "go"}
	read := api.Message{Role: api.MessageRoleTool, EvidenceHandles: []string{"read#1"}, ToolResult: &api.ToolResult{Tool: "read"}}
	dispatch := api.Message{Role: api.MessageRoleTool, EvidenceHandles: []string{"task#1"}, ToolResult: &api.ToolResult{Tool: "task", Dispatch: &api.WorkerDispatch{WorkerID: "w1"}}}
	command := api.Message{Role: api.MessageRoleTool, EvidenceHandles: []string{"command#1"}, ToolResult: &api.ToolResult{Tool: "command"}}
	control := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "update_progress"}}
	for _, tc := range []struct {
		name    string
		history []api.Message
		want    bool
	}{
		{"no tools", []api.Message{user}, false},
		{"control tool only", []api.Message{user, control}, false},
		{"earlier window does not count", []api.Message{read, user}, false},
		{"handle", []api.Message{user, read}, true},
		{"dispatch with its printed handle", []api.Message{user, dispatch}, true},
		{"a command prints its handle", []api.Message{user, command}, true},
	} {
		if got := guidance.IntentWindowHasCitableObservations(tc.history); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
	handles := guidance.IntentWindowHandles([]api.Message{read, user, {Role: api.MessageRoleTool, EvidenceHandles: []string{"read#2"}}, {Role: api.MessageRoleTool, EvidenceHandles: []string{"task#1"}}}, 1)
	if len(handles) != 1 || handles[0] != "task#1" {
		t.Fatalf("handles = %v", handles)
	}
}

func TestIntentWindowWorkerFactsReadOnlyStructuredRows(t *testing.T) {
	t.Parallel()
	history := []api.Message{
		{Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "go"},
		{Role: api.MessageRoleAssistant, Content: "All workers succeeded."},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "task", Dispatch: &api.WorkerDispatch{WorkerID: "w1", AgentType: "explore"}}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "task", Dispatch: &api.WorkerDispatch{WorkerID: "w2", AgentType: "implement"}}},
		{Role: api.MessageRoleUser, Visibility: api.MessageVisibilityInternal, WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "w1", AgentType: "explore", Status: "completed"}},
	}
	got := guidance.IntentWindowWorkerFacts(history)
	if len(got) != 2 || got[0] != (guidance.MidTurnWorkerFact{AgentType: "explore", Status: "completed"}) || got[1].Status != "started" {
		t.Fatalf("facts = %+v", got)
	}
}

func TestMidTurnTextHasSpeech(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"":               false,
		"[read#3]":       false,
		"Working on it.": true,
		"`[read#3]`":     true,
		"[task#1]":       false,
		"[pr#123]":       true,
	} {
		if got := guidance.MidTurnTextHasSpeech(text); got != want {
			t.Errorf("%q: got %v", text, got)
		}
	}
}
