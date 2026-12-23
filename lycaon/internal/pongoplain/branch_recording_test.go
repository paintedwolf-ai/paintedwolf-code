package pongoplain

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/testutil"
)

func recordRenders(t *testing.T, rec *BranchRecorder, src string, renders ...map[string]any) {
	t.Helper()
	tpl, err := Compile(src)
	testutil.FailErr(t, "compile", err)
	ActiveBranchRecorder.Store(rec)
	defer ActiveBranchRecorder.Store(nil)
	for _, data := range renders {
		if _, err := ExecuteDetached(tpl, data); err != nil {
			t.Fatalf("render %v: %v", data, err)
		}
	}
}

func TestBranchRecorderCountsEveryArmAtItsInspectedSite(t *testing.T) {
	src := "{% if a %}A{% elif b %}B{% else %}C{% endif %}\n{% for x in xs %}{{ x }}{% empty %}E{% endfor %}"
	rec := &BranchRecorder{Aliases: map[string]string{InlineTemplateID(src): "greeting.md"}}
	recordRenders(t, rec, src,
		map[string]any{"a": true, "xs": []int{1}},
		map[string]any{"b": true},
		map[string]any{},
	)

	analysis, err := Inspect(src, Isolated)
	testutil.FailErr(t, "inspect", err)
	want := map[BranchKind][2]int{
		BranchIf:    {1, 2},
		BranchElif:  {1, 1},
		BranchElse:  {1, 2},
		BranchFor:   {1, 2},
		BranchEmpty: {2, 1},
	}
	if len(rec.Hits) != len(want) || len(analysis.Branches) != len(want) {
		t.Fatalf("hits = %d, inspected branches = %d, want %d", len(rec.Hits), len(analysis.Branches), len(want))
	}
	for _, spec := range analysis.Branches {
		hit := rec.Hits[branchKey("greeting.md", spec.Line, spec.Col, spec.Kind)]
		if hit == nil {
			t.Fatalf("no hit at the inspected %s site %d:%d; hits %v", spec.Kind, spec.Line, spec.Col, rec.Hits)
		}
		if hit.Template != "greeting.md" || hit.RawTemplate != InlineTemplateID(src) {
			t.Errorf("%s hit attributed to %q (raw %q)", spec.Kind, hit.Template, hit.RawTemplate)
		}
		if got := [2]int{hit.TakenTrue, hit.TakenFalse}; got != want[spec.Kind] {
			t.Errorf("%s taken true/false = %v, want %v", spec.Kind, got, want[spec.Kind])
		}
	}
}

func conditionHits(rec *BranchRecorder) map[BranchKind]*ConditionHit {
	out := map[BranchKind]*ConditionHit{}
	for _, hit := range rec.Conditions {
		out[hit.Kind] = hit
	}
	return out
}

func TestObservedConditionsMarkAtomsTheEvaluatorCannotRead(t *testing.T) {
	// A false left operand short-circuits the filter that would fail.
	src := `{% if a and d|date:"2006" %}x{% elif f(a) %}y{% endif %}`
	rec := &BranchRecorder{ObserveConditions: true, Aliases: map[string]string{InlineTemplateID(src): "guard.md"}}
	recordRenders(t, rec, src, map[string]any{"a": false, "d": "not a time"})

	hits := conditionHits(rec)
	short := hits[BranchIf]
	if short == nil || short.Template != "guard.md" {
		t.Fatalf("if condition hit = %+v", short)
	}
	if want := []string{"a", `d|date:"2006"`}; !slices.Equal(short.Atoms, want) {
		t.Fatalf("if atoms = %q, want %q", short.Atoms, want)
	}
	if len(short.Vectors) != 1 {
		t.Fatalf("if vectors = %d, want 1", len(short.Vectors))
	}
	if v := short.Vectors[0]; !slices.Equal(v.Atoms, []Truth{False, Unknown}) || v.Decision || v.Recomposes {
		t.Fatalf("short-circuited vector = %+v, want [False Unknown] deciding false without recomposition", *v)
	}

	// A call is outside the expression grammar, so its atoms are not observed.
	unparsed := hits[BranchElif]
	if unparsed == nil || len(unparsed.Atoms) != 0 || len(unparsed.Vectors) != 1 {
		t.Fatalf("unparsable elif hit = %+v", unparsed)
	}
	if v := unparsed.Vectors[0]; len(v.Atoms) != 0 || v.Decision || v.Recomposes {
		t.Fatalf("unparsable vector = %+v, want no atoms and no recomposition", *v)
	}
}

func TestInspectSkipsOpaqueRegionsAndToleratesTagMarkers(t *testing.T) {
	type branch struct {
		kind BranchKind
		expr string
	}
	for _, tc := range []struct {
		src  string
		want []branch
	}{
		{`{# {% if a %} #}{% if b %}{% endif %}`, []branch{{BranchIf, "b"}}},
		{`{% comment %}{% if a %}{% endcomment %}{% if b %}{% endif %}`, []branch{{BranchIf, "b"}}},
		{`{% verbatim %}{% for x in y %}{% endverbatim %}`, nil},
		{`{# never closed {% if a %}`, nil},
		{`{% %}x{% if a %}{% endif %}`, []branch{{BranchIf, "a"}}},
		{`{%- if a -%}x{%- endif -%}`, []branch{{BranchIf, "a"}}},
		{`{% - if a %}{% endif %}`, []branch{{BranchIf, "a"}}},
		{`{%- - %}`, nil},
		{`{% if a %}{% elif b %}{% else %}{% endif %}`, []branch{{BranchIf, "a"}, {BranchElif, "b"}, {BranchElse, ""}}},
		{`{% for x in xs %}a{% empty %}b{% endfor %}`, []branch{{BranchFor, "x in xs"}, {BranchEmpty, ""}}},
		{`{% if a %}{% unclosed`, []branch{{BranchIf, "a"}}},
	} {
		analysis, err := Inspect(tc.src, Isolated)
		if err != nil {
			t.Errorf("Inspect(%q): %v", tc.src, err)
			continue
		}
		var got []branch
		for _, b := range analysis.Branches {
			got = append(got, branch{b.Kind, b.Expression})
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("Inspect(%q) branches = %v, want %v", tc.src, got, tc.want)
		}
	}
}

func TestInspectDependenciesAndRefusals(t *testing.T) {
	composed, err := Inspect(`{% include "a.md" %}{% include 'b.md' with x=1 %}`, Composed)
	testutil.FailErr(t, "inspect composed", err)
	if want := []string{"a.md", "b.md"}; !slices.Equal(composed.Dependencies, want) {
		t.Fatalf("dependencies = %q, want %q", composed.Dependencies, want)
	}
	isolated, err := Inspect(`{% include "a.md" %}`, Isolated)
	testutil.FailErr(t, "inspect isolated", err)
	if len(isolated.Dependencies) != 0 {
		t.Fatalf("isolated dependencies = %q, want none", isolated.Dependencies)
	}

	for name, tc := range map[string]struct {
		src     string
		profile Profile
		want    error
	}{
		"wall clock":    {`{% now "2006" %}`, Isolated, ErrNondeterministic},
		"too many tags": {strings.Repeat(`{% x %}`, MaxTemplateTags+1), Isolated, ErrSourceLimit},
		"loop nesting":  {`{% for a in x %}{% for b in x %}{% for c in x %}`, Isolated, ErrExecutionLimit},
	} {
		if _, err := Inspect(tc.src, tc.profile); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	if _, err := Inspect(`x`, Profile(0)); err == nil {
		t.Fatal("Inspect accepted an unknown profile")
	}
}

// An unobserved render produces the observed render's output and records no
// branch, condition or render.
func TestUnobservedRenderRecordsNothing(t *testing.T) {
	src := "{% if a and b %}A{% else %}C{% endif %}{% for x in xs %}{{ x }}{% empty %}E{% endfor %}"
	tpl, err := Compile(src)
	testutil.FailErr(t, "compile", err)
	data := map[string]any{"a": true, "b": false, "xs": []int{1, 2}}
	want, err := ExecuteDetached(tpl, data)
	testutil.FailErr(t, "plain render", err)
	rec := &BranchRecorder{ObserveConditions: true}
	ActiveBranchRecorder.Store(rec)
	defer ActiveBranchRecorder.Store(nil)
	got, err := ExecuteDetachedUnobserved(tpl, data)
	testutil.FailErr(t, "unobserved render", err)
	if got != want {
		t.Fatalf("unobserved render = %q, want %q", got, want)
	}
	if len(rec.Hits) != 0 || len(rec.Conditions) != 0 || len(rec.Rendered) != 0 {
		t.Fatalf("unobserved render recorded hits=%d conditions=%d rendered=%v", len(rec.Hits), len(rec.Conditions), rec.Rendered)
	}
	if _, err := Execute(t.Context(), tpl, data); err != nil {
		t.Fatalf("observed render: %v", err)
	}
	if len(rec.Hits) == 0 || len(rec.Conditions) == 0 || len(rec.Rendered) != 1 {
		t.Fatalf("observed render recorded hits=%d conditions=%d rendered=%v", len(rec.Hits), len(rec.Conditions), rec.Rendered)
	}
}

func TestObserveOutputCapturesSealedHostsyntaxValues(t *testing.T) {
	type holder struct {
		Nested hostsyntax.CallShape `json:"nested"`
	}
	jsonVal, err := hostsyntax.NewJSON(map[string]any{"k": "v"})
	testutil.FailErr(t, "NewJSON", err)
	toolCall := hostsyntax.NewToolCall("recall", map[string]any{"query": "handle:1"}, false)
	callShape := hostsyntax.NewCallShape("submit_verdict(verdict={verdict: APPROVED})")
	shellCmd := hostsyntax.ShellCommand("ls", "-la")
	pyPath := hostsyntax.PythonFolderPath("output", "a.txt")

	tpl, err := Compile("{{ call }} | {{ nested.Nested }} | {{ list.0 }} | {{ map.py }} | {{ json }} | {{ plain }}")
	testutil.FailErr(t, "compile", err)

	var seen []EmittedValue
	rec := &BranchRecorder{
		ObserveOutput: func(_ string, out string, obs OutputObservation) {
			if !obs.Observed {
				t.Errorf("ObserveOutput reported Observed=false: %s", obs.ObserveErr)
			}
			for _, ev := range obs.Emitted {
				if out[ev.Start:ev.End] != ev.Value.String() {
					t.Errorf("emitted span [%d:%d]=%q != %q", ev.Start, ev.End, out[ev.Start:ev.End], ev.Value.String())
				}
			}
			seen = append(seen, obs.Emitted...)
		},
	}
	ActiveBranchRecorder.Store(rec)
	defer ActiveBranchRecorder.Store(nil)

	_, err = Execute(t.Context(), tpl, map[string]any{
		"call":   toolCall,
		"nested": holder{Nested: callShape},
		"list":   []any{shellCmd},
		"map":    map[string]any{"py": pyPath},
		"json":   jsonVal,
		"plain":  toolCall.String(),
	})
	testutil.FailErr(t, "execute", err)

	want := []hostsyntax.Encoded{toolCall, callShape, shellCmd, pyPath, jsonVal}
	if len(seen) != len(want) {
		t.Fatalf("captured %d sealed values (%#v), want %d (plain string must not be captured)", len(seen), seen, len(want))
	}
	var gotVals []hostsyntax.Encoded
	for _, ev := range seen {
		gotVals = append(gotVals, ev.Value)
	}
	for _, w := range want {
		if !slices.Contains(gotVals, w) {
			t.Errorf("missing sealed value %T (%s) in ObserveOutput encoded slice", w, w.String())
		}
	}
}

func TestObserveOutputCreditsOnlyActuallyEmittedEncodedValues(t *testing.T) {
	if ObservingOutput(t.Context()) {
		t.Fatal("ObservingOutput must be false when no recorder is active")
	}

	toolCall := hostsyntax.NewToolCall("recall", map[string]any{"query": "handle:1"}, false)
	otherCall := hostsyntax.NewToolCall("read", map[string]any{"path": "a.go"}, false)

	tpl, err := Compile("{% if use_sealed %}{{ sealed }}{% else %}{{ plain }}{% endif %}{% if guarded %} ok{% endif %}")
	testutil.FailErr(t, "compile", err)

	var seen []EmittedValue
	rec := &BranchRecorder{
		ObserveOutput: func(_ string, _ string, obs OutputObservation) {
			seen = append([]EmittedValue(nil), obs.Emitted...)
		},
	}
	ActiveBranchRecorder.Store(rec)
	defer ActiveBranchRecorder.Store(nil)

	if !ObservingOutput(t.Context()) {
		t.Fatal("ObservingOutput must be true when ObserveOutput recorder is active")
	}

	// Unselected branch + unused key + truthiness-only guard must emit zero sealed values.
	out, err := Execute(t.Context(), tpl, map[string]any{
		"use_sealed": false,
		"sealed":     toolCall,
		"unused":     toolCall,
		"guarded":    otherCall,
		"plain":      toolCall.String(),
	})
	testutil.FailErr(t, "execute unselected", err)
	if out != toolCall.String()+" ok" {
		t.Fatalf("unexpected output: %q", out)
	}
	if len(seen) != 0 {
		t.Fatalf("unselected branch / unused key / truthiness guard credited %#v, want none", seen)
	}

	// Selected branch must emit only the actually-formatted sealed value.
	seen = nil
	out, err = Execute(t.Context(), tpl, map[string]any{
		"use_sealed": true,
		"sealed":     toolCall,
		"unused":     otherCall,
		"guarded":    otherCall,
		"plain":      "unused",
	})
	testutil.FailErr(t, "execute selected", err)
	if out != toolCall.String()+" ok" {
		t.Fatalf("unexpected output: %q", out)
	}
	if len(seen) != 1 || seen[0].Value != toolCall || out[seen[0].Start:seen[0].End] != toolCall.String() {
		t.Fatalf("selected branch emitted %#v, want [%v]", seen, toolCall)
	}

	// Comparison and filtering in conditions preserve ordinary string behavior
	// and never credit provenance when only a plain string is emitted.
	cmpTpl, err := Compile("{% if sealed == plain and sealed|length > 0 %}{{ plain }}{% endif %}")
	testutil.FailErr(t, "compile cmp", err)
	seen = nil
	out, err = Execute(t.Context(), cmpTpl, map[string]any{
		"sealed": toolCall,
		"plain":  toolCall.String(),
	})
	testutil.FailErr(t, "execute cmp", err)
	if out != toolCall.String() {
		t.Fatalf("comparison/length on sealed value broke ordinary string behavior: got %q", out)
	}
	if len(seen) != 0 {
		t.Fatalf("comparison/filter credited %#v when only plain string was emitted, want none", seen)
	}
}

func TestObserveOutputFilterAndComposedProvenance(t *testing.T) {
	toolCall := hostsyntax.NewToolCall("recall", map[string]any{"query": "handle:1"}, false)
	otherCall := hostsyntax.NewToolCall("read", map[string]any{"path": "a.go"}, false)

	var seen []EmittedValue
	rec := &BranchRecorder{
		ObserveOutput: func(_ string, _ string, obs OutputObservation) {
			seen = append([]EmittedValue(nil), obs.Emitted...)
		},
	}
	ActiveBranchRecorder.Store(rec)
	defer ActiveBranchRecorder.Store(nil)

	// ComposedSpans attaches provenance to its specific field and byte spans:
	// (a) literal output "composed" with an unused ComposedSpans credits nothing;
	// (b) a suppressed field (cause == what) credits nothing even when what has
	//     the same text as a plain string;
	// (c) when cause != what, the template emits cause and credits only cause's span.
	rejectLikeTpl, err := Compile("{{ what }}{% if cause and cause != what %} | {{ cause }}{% endif %}")
	testutil.FailErr(t, "compile reject-like", err)

	seen = nil
	out, err := Execute(t.Context(), rejectLikeTpl, map[string]any{
		"what":   "composed",
		"unused": ComposedSpans(toolCall.String(), EmittedValue{Start: 0, End: len(toolCall.String()), Value: toolCall}),
	})
	testutil.FailErr(t, "execute literal composed", err)
	if out != "composed" || len(seen) != 0 {
		t.Fatalf("literal composed output = %q, seen = %#v, want 'composed' and empty", out, seen)
	}

	seen = nil
	out, err = Execute(t.Context(), rejectLikeTpl, map[string]any{
		"what":  toolCall.String(),
		"cause": ComposedSpans(toolCall.String(), EmittedValue{Start: 0, End: len(toolCall.String()), Value: toolCall}),
	})
	testutil.FailErr(t, "execute suppressed composed", err)
	if out != toolCall.String() || len(seen) != 0 {
		t.Fatalf("suppressed composed field output = %q, seen = %#v, want plain output and empty provenance", out, seen)
	}

	seen = nil
	causeText := "Run " + toolCall.String()
	out, err = Execute(t.Context(), rejectLikeTpl, map[string]any{
		"what":  "Blocked.",
		"cause": ComposedSpans(causeText, EmittedValue{Start: 4, End: len(causeText), Value: toolCall}),
	})
	testutil.FailErr(t, "execute emitted composed", err)
	if out != "Blocked. | "+causeText || len(seen) != 1 || seen[0].Value != hostsyntax.Encoded(toolCall) || out[seen[0].Start:seen[0].End] != toolCall.String() {
		t.Fatalf("emitted composed field output = %q, seen = %#v, want [%v]", out, seen, toolCall)
	}

	// Decision 957: filter selection follows pongo2's actual evaluated result.
	// {{ "present"|default:sealed }} {{ plain }} selects "present", so sealed is
	// not credited and plain cannot borrow provenance.
	defaultLitTpl, err := Compile(`{{ "present"|default:sealed }} {{ plain }}`)
	testutil.FailErr(t, "compile default literal", err)
	seen = nil
	out, err = Execute(t.Context(), defaultLitTpl, map[string]any{
		"sealed": toolCall,
		"plain":  toolCall.String(),
	})
	testutil.FailErr(t, "execute default literal", err)
	if out != "present "+toolCall.String() || len(seen) != 0 {
		t.Fatalf("default literal output = %q, seen = %#v, want empty provenance", out, seen)
	}

	// Chained filters evaluate intermediate results, not a prior input.
	chainedTpl, err := Compile(`{{ empty|default:winner|default:sealed }} {{ plain }}`)
	testutil.FailErr(t, "compile chained default", err)
	seen = nil
	out, err = Execute(t.Context(), chainedTpl, map[string]any{
		"empty":  "",
		"winner": "present",
		"sealed": toolCall,
		"plain":  toolCall.String(),
	})
	testutil.FailErr(t, "execute chained default", err)
	if out != "present "+toolCall.String() || len(seen) != 0 {
		t.Fatalf("chained default output = %q, seen = %#v, want empty provenance", out, seen)
	}

	// When default actually selects the sealed value, it is credited; when
	// followed by a mutating filter (upper), credit is dropped.
	defaultSelectTpl, err := Compile(`{{ empty|default:sealed }}`)
	testutil.FailErr(t, "compile default select", err)
	seen = nil
	out, err = Execute(t.Context(), defaultSelectTpl, map[string]any{
		"empty":  "",
		"sealed": toolCall,
	})
	testutil.FailErr(t, "execute default select", err)
	if out != toolCall.String() || len(seen) != 1 || seen[0].Value != hostsyntax.Encoded(toolCall) || out[seen[0].Start:seen[0].End] != toolCall.String() {
		t.Fatalf("default select output = %q, seen = %#v, want [%v]", out, seen, toolCall)
	}

	mutatedTpl, err := Compile(`{{ empty|default:sealed|upper }}`)
	testutil.FailErr(t, "compile mutated filter", err)
	seen = nil
	_, err = Execute(t.Context(), mutatedTpl, map[string]any{
		"empty":  "",
		"sealed": toolCall,
	})
	testutil.FailErr(t, "execute mutated filter", err)
	if len(seen) != 0 {
		t.Fatalf("mutating filter credited %#v, want none", seen)
	}

	// join preserves provenance of joined sealed elements.
	joinTpl, err := Compile(`{{ calls|join:", " }}`)
	testutil.FailErr(t, "compile join", err)
	seen = nil
	out, err = Execute(t.Context(), joinTpl, map[string]any{
		"calls": []any{toolCall, otherCall},
	})
	testutil.FailErr(t, "execute join", err)
	if out != toolCall.String()+", "+otherCall.String() || len(seen) != 2 || out[seen[0].Start:seen[0].End] != toolCall.String() || out[seen[1].Start:seen[1].End] != otherCall.String() {
		t.Fatalf("join output = %q, seen = %#v, want 2 calls with exact spans", out, seen)
	}
}

func TestObserveOutputOpaqueVerbatimEscapingAndIsolation(t *testing.T) {
	toolCall := hostsyntax.NewToolCall("recall", map[string]any{"query": "handle:1"}, false)
	var lastObs OutputObservation
	rec := &BranchRecorder{
		ObserveOutput: func(_ string, _ string, obs OutputObservation) {
			lastObs = obs
		},
	}
	ActiveBranchRecorder.Store(rec)
	defer ActiveBranchRecorder.Store(nil)

	// Verbatim, comment, nested branches, autoescape, and quoted "}}" inside {{ ... }}
	// must all preserve exact output parity (Observed == true) and exact spans.
	cases := []struct {
		name string
		src  string
		vars map[string]any
		want string
	}{
		{
			name: "verbatim opaque block",
			src:  `{% verbatim %}{{ not_eval }}{% endverbatim %} {{ sealed }}`,
			vars: map[string]any{"sealed": toolCall},
			want: `{{ not_eval }} ` + toolCall.String(),
		},
		{
			name: "comment opaque block",
			src:  `{% comment %}{{ ignored }}{% endcomment %}{{ sealed }}`,
			vars: map[string]any{"sealed": toolCall},
			want: toolCall.String(),
		},
		{
			name: "quoted closing braces inside expression",
			src:  `{{ "a}}b" }}|{{ sealed }}`,
			vars: map[string]any{"sealed": toolCall},
			want: `a}}b|` + toolCall.String(),
		},
		{
			name: "autoescape preserves parity",
			src:  `{% autoescape on %}{{ html }}{% endautoescape %}`,
			vars: map[string]any{"html": "<script>"},
			want: "&lt;script&gt;",
		},
		{
			name: "nested branches",
			src:  `{% if a %}{% if b %}{{ sealed }}{% endif %}{% endif %}`,
			vars: map[string]any{"a": true, "b": true, "sealed": toolCall},
			want: toolCall.String(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tpl, err := Compile(tc.src)
			testutil.FailErr(t, "compile "+tc.name, err)
			lastObs = OutputObservation{}
			out, err := Execute(t.Context(), tpl, tc.vars)
			testutil.FailErr(t, "execute "+tc.name, err)
			if out != tc.want {
				t.Fatalf("out = %q, want %q", out, tc.want)
			}
			if !lastObs.Observed {
				t.Fatalf("Observed = false (err=%q), want true", lastObs.ObserveErr)
			}
		})
	}

	// Observer failure/divergence must never corrupt real output or real error;
	// verify runProvenanceObserver reports Observed=false cleanly on divergence.
	tpl, err := Compile(`hello {{ x }}`)
	testutil.FailErr(t, "compile diverge", err)
	norm, prov, _, err := normalizeContext(map[string]any{"x": "world"}, true)
	testutil.FailErr(t, "normalize", err)
	divObs := runProvenanceObserver(t.Context(), tpl, norm, prov, "different-real-output")
	if divObs.Observed || divObs.ObserveErr == "" {
		t.Fatalf("divergent observer = %+v, want Observed=false with ObserveErr", divObs)
	}
}
