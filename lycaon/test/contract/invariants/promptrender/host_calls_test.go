package promptrender

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/flosch/pongo2/v6"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// For every tool in the stock catalog:
//   - a call passed as a plain string in template inputs is rejected as
//     "neither authored whole nor host-built";
//   - a plain string rendered alongside an unrelated matching sealed ToolCall
//     under an unused key is still rejected;
//   - a plain string rendered in the taken branch when a matching sealed
//     ToolCall sits in an unselected branch is still rejected;
//   - the same call passed as a sealed hostsyntax.ToolCall and actually
//     emitted (directly or in a taken branch) is accepted;
//   - a hostsyntax.CallShape whose text parses as a tool call still runs
//     through call validation and is rejected if its arguments are invalid;
//   - a hostsyntax.CallShape whose text is classified as an outline by the
//     call parser is accepted.
func TestRenderedCallAuditCatalogProvenance(t *testing.T) {
	s, err := LoadStock(t.Context())
	testutil.FailErr(t, "LoadStock", err)

	tools := slices.Sorted(maps.Keys(s.Schemas.Tools))
	if len(tools) == 0 {
		t.Fatal("stock schema catalog has no tools")
	}

	tpl, err := pongoplain.Compile("Use {{ call }} now.")
	testutil.FailErr(t, "compile template", err)
	branchTpl, err := pongoplain.Compile("{% if use_sealed %}Use {{ sealed }} now.{% else %}Use {{ plain }} now.{% endif %}")
	testutil.FailErr(t, "compile branch template", err)
	suppressedTpl, err := pongoplain.Compile("{{ what }}{% if cause and cause != what %} {{ cause }}{% endif %}")
	testutil.FailErr(t, "compile suppressed-field template", err)
	compareTpl, err := pongoplain.Compile("{% if sealed == plain and sealed|upper == upper %}{{ plain }}{% endif %}")
	testutil.FailErr(t, "compile comparison template", err)
	defaultLitTpl, err := pongoplain.Compile(`{{ "present"|default:sealed }} {{ plain }}`)
	testutil.FailErr(t, "compile default literal template", err)
	chainedDefaultTpl, err := pongoplain.Compile(`{{ empty|default:winner|default:sealed }} {{ plain }}`)
	testutil.FailErr(t, "compile chained default template", err)
	defaultSelectTpl, err := pongoplain.Compile(`{{ empty|default:sealed }}`)
	testutil.FailErr(t, "compile default select template", err)

	runTemplate := func(t *testing.T, tmpl *pongo2.Template, values map[string]any) []string {
		t.Helper()
		tracker := hoststate.NewCoverageTracker()
		audit := newRenderedCallAudit(nil, s.Names.KnownName, stockCallSchemas(s))
		tracker.ObserveOutputs(audit.observe)
		ctx := tracker.TemplateRecordingContext(t.Context())
		restore := tracker.Install()
		defer restore()

		_, err := pongoplain.Execute(ctx, tmpl, values)
		testutil.FailErr(t, "execute template", err)
		return audit.violations()
	}

	for _, tool := range tools {
		if !s.Names.KnownName(tool) {
			continue
		}
		sealed := hostsyntax.NewToolCall(tool, nil, true)

		// Negative: plain string spliced into template inputs must be reported.
		gotPlain := runTemplate(t, tpl, map[string]any{"call": sealed.String()})
		if len(gotPlain) != 1 || !strings.Contains(gotPlain[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s plain string: violations = %v, want single 'neither authored whole nor host-built'", tool, gotPlain)
		}

		// Negative: unrelated matching sealed ToolCall under an unused key must not credit a plain string.
		gotUnused := runTemplate(t, tpl, map[string]any{"call": sealed.String(), "unused_sealed": sealed})
		if len(gotUnused) != 1 || !strings.Contains(gotUnused[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s unused sealed key: violations = %v, want single 'neither authored whole nor host-built'", tool, gotUnused)
		}

		// Negative: matching sealed ToolCall in an unselected branch must not credit a plain string.
		gotUnselected := runTemplate(t, branchTpl, map[string]any{"use_sealed": false, "sealed": sealed, "plain": sealed.String()})
		if len(gotUnselected) != 1 || !strings.Contains(gotUnselected[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s unselected branch: violations = %v, want single 'neither authored whole nor host-built'", tool, gotUnselected)
		}

		// Negative: matching ComposedSpans suppressed by template guard (cause == what) must not credit plain what.
		gotSuppressed := runTemplate(t, suppressedTpl, map[string]any{
			"what":  sealed.String(),
			"cause": pongoplain.ComposedSpans(sealed.String(), pongoplain.EmittedValue{Start: 0, End: len(sealed.String()), Value: sealed}),
		})
		if len(gotSuppressed) != 1 || !strings.Contains(gotSuppressed[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s suppressed composed field: violations = %v, want single 'neither authored whole nor host-built'", tool, gotSuppressed)
		}

		// Negative: comparison/filter in condition does not credit plain emission.
		gotCompare := runTemplate(t, compareTpl, map[string]any{
			"sealed": sealed,
			"plain":  sealed.String(),
			"upper":  strings.ToUpper(sealed.String()),
		})
		if len(gotCompare) != 1 || !strings.Contains(gotCompare[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s comparison/filter without emission: violations = %v, want single 'neither authored whole nor host-built'", tool, gotCompare)
		}

		// Negative (Decision 957): default filter selecting a literal does not credit sealed fallback.
		gotDefaultLit := runTemplate(t, defaultLitTpl, map[string]any{"sealed": sealed, "plain": sealed.String()})
		if len(gotDefaultLit) != 1 || !strings.Contains(gotDefaultLit[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s default literal with sealed fallback: violations = %v, want single 'neither authored whole nor host-built'", tool, gotDefaultLit)
		}

		// Negative (Decision 957): chained default filters selecting an intermediate winner do not credit sealed fallback.
		gotChained := runTemplate(t, chainedDefaultTpl, map[string]any{"empty": "", "winner": "present", "sealed": sealed, "plain": sealed.String()})
		if len(gotChained) != 1 || !strings.Contains(gotChained[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s chained default with sealed fallback: violations = %v, want single 'neither authored whole nor host-built'", tool, gotChained)
		}

		// Positive: default filter actually selecting the sealed value is accepted.
		if gotSelectedDefault := runTemplate(t, defaultSelectTpl, map[string]any{"empty": "", "sealed": sealed}); len(gotSelectedDefault) != 0 {
			t.Errorf("tool %s default selecting sealed: violations = %v, want none", tool, gotSelectedDefault)
		}

		// Positive: matching sealed ToolCall in the selected branch is accepted.
		if gotSelected := runTemplate(t, branchTpl, map[string]any{"use_sealed": true, "sealed": sealed, "plain": sealed.String()}); len(gotSelected) != 0 {
			t.Errorf("tool %s selected branch: violations = %v, want none", tool, gotSelected)
		}

		// Positive: same call passed as a sealed hostsyntax.ToolCall must be accepted.
		if gotSealed := runTemplate(t, tpl, map[string]any{"call": sealed}); len(gotSealed) != 0 {
			t.Errorf("tool %s sealed ToolCall: violations = %v, want none", tool, gotSealed)
		}

		// Shapes never bypass call validation when the span parses as a tool call.
		invalidCallAsShape := hostsyntax.NewCallShape(tool + `(undeclared_audit_probe_arg="x")`)
		gotInvalidShape := runTemplate(t, tpl, map[string]any{"call": invalidCallAsShape})
		if len(gotInvalidShape) != 1 || !strings.Contains(gotInvalidShape[0], "host-built call is rejected") {
			t.Errorf("tool %s CallShape with parseable invalid call: violations = %v, want 'host-built call is rejected'", tool, gotInvalidShape)
		}

		// A CallShape whose span the call parser classifies as an outline is accepted.
		outlineShape := hostsyntax.NewCallShape(tool + `({outline: UNQUOTED})`)
		if gotOutline := runTemplate(t, tpl, map[string]any{"call": outlineShape}); len(gotOutline) != 0 {
			t.Errorf("tool %s CallShape outline: violations = %v, want none", tool, gotOutline)
		}
	}
}

// Decision 965: provenance credit is strictly per-occurrence (never reused
// across separate occurrences in the same render, including across composed
// fields), while valid repeated host emissions are accepted.
func TestRenderedCallAuditPerOccurrenceProvenance(t *testing.T) {
	s, err := LoadStock(t.Context())
	testutil.FailErr(t, "LoadStock", err)

	tools := slices.Sorted(maps.Keys(s.Schemas.Tools))
	if len(tools) == 0 {
		t.Fatal("stock schema catalog has no tools")
	}

	pairTpl, err := pongoplain.Compile("{{ first }} {{ second }}")
	testutil.FailErr(t, "compile pair template", err)
	singleTpl, err := pongoplain.Compile("{{ body }}")
	testutil.FailErr(t, "compile single template", err)

	runTemplate := func(t *testing.T, tmpl *pongo2.Template, values map[string]any) []string {
		t.Helper()
		tracker := hoststate.NewCoverageTracker()
		audit := newRenderedCallAudit(nil, s.Names.KnownName, stockCallSchemas(s))
		tracker.ObserveOutputs(audit.observe)
		ctx := tracker.TemplateRecordingContext(t.Context())
		restore := tracker.Install()
		defer restore()

		_, err := pongoplain.Execute(ctx, tmpl, values)
		testutil.FailErr(t, "execute template", err)
		return audit.violations()
	}

	for _, tool := range tools {
		if !s.Names.KnownName(tool) {
			continue
		}
		sealed := hostsyntax.NewToolCall(tool, nil, true)
		plain := sealed.String()

		// Mixed origins in either order: one sealed emission must not credit a plain duplicate.
		gotSealedFirst := runTemplate(t, pairTpl, map[string]any{"first": sealed, "second": plain})
		if len(gotSealedFirst) != 1 || !strings.Contains(gotSealedFirst[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s {{ sealed }} {{ plain }}: violations = %v, want single 'neither authored whole nor host-built'", tool, gotSealedFirst)
		}
		gotPlainFirst := runTemplate(t, pairTpl, map[string]any{"first": plain, "second": sealed})
		if len(gotPlainFirst) != 1 || !strings.Contains(gotPlainFirst[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s {{ plain }} {{ sealed }}: violations = %v, want single 'neither authored whole nor host-built'", tool, gotPlainFirst)
		}

		// Valid repeated host emissions are accepted.
		if gotBothSealed := runTemplate(t, pairTpl, map[string]any{"first": sealed, "second": sealed}); len(gotBothSealed) != 0 {
			t.Errorf("tool %s {{ sealed }} {{ sealed }}: violations = %v, want none", tool, gotBothSealed)
		}

		// Mixed origins across composition (both orders within a composed field and across two fields).
		compSealedFirst := pongoplain.ComposedSpans(
			plain+" "+plain,
			pongoplain.EmittedValue{Start: 0, End: len(plain), Value: sealed},
		)
		if got := runTemplate(t, singleTpl, map[string]any{"body": compSealedFirst}); len(got) != 1 || !strings.Contains(got[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s composed sealed+plain: violations = %v, want single 'neither authored whole nor host-built'", tool, got)
		}
		compPlainFirst := pongoplain.ComposedSpans(
			plain+" "+plain,
			pongoplain.EmittedValue{Start: len(plain) + 1, End: len(plain)*2 + 1, Value: sealed},
		)
		if got := runTemplate(t, singleTpl, map[string]any{"body": compPlainFirst}); len(got) != 1 || !strings.Contains(got[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s composed plain+sealed: violations = %v, want single 'neither authored whole nor host-built'", tool, got)
		}
		compOnly := pongoplain.ComposedSpans(plain, pongoplain.EmittedValue{Start: 0, End: len(plain), Value: sealed})
		if got := runTemplate(t, pairTpl, map[string]any{"first": compOnly, "second": plain}); len(got) != 1 || !strings.Contains(got[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s composed field + plain field: violations = %v, want single 'neither authored whole nor host-built'", tool, got)
		}
		if got := runTemplate(t, pairTpl, map[string]any{"first": plain, "second": compOnly}); len(got) != 1 || !strings.Contains(got[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s plain field + composed field: violations = %v, want single 'neither authored whole nor host-built'", tool, got)
		}

		// Valid repeated composed emissions are accepted.
		compBoth := pongoplain.ComposedSpans(
			plain+" "+plain,
			pongoplain.EmittedValue{Start: 0, End: len(plain), Value: sealed},
			pongoplain.EmittedValue{Start: len(plain) + 1, End: len(plain)*2 + 1, Value: sealed},
		)
		if got := runTemplate(t, singleTpl, map[string]any{"body": compBoth}); len(got) != 0 {
			t.Errorf("tool %s composed repeated sealed: violations = %v, want none", tool, got)
		}
		if got := runTemplate(t, pairTpl, map[string]any{"first": compOnly, "second": compOnly}); len(got) != 0 {
			t.Errorf("tool %s two composed sealed fields: violations = %v, want none", tool, got)
		}
	}
}

// TestRenderedCallAuditNoGlobalTextPoolOrNeighborCredit proves Item 43 and Item 45:
//   - a fixture or unrelated template unit can never credit a dynamic call;
//   - an authored call in the same template never credits an adjacent identical
//     plain dynamic call (even when mixing authored, host-built, and untrusted
//     identical fragments in one render, including repeated calls);
//   - missing or divergent observation (Observed=false) fails closed explicitly.
func TestRenderedCallAuditNoGlobalTextPoolOrNeighborCredit(t *testing.T) {
	s, err := LoadStock(t.Context())
	testutil.FailErr(t, "LoadStock", err)
	schemas := stockCallSchemas(s)
	sealed := hostsyntax.NewToolCall("recall", map[string]any{"query": "handle:1"}, false)
	plain := sealed.String()

	// Even when the audit is constructed with unrelated templates and fixture units
	// containing the exact same call text, a dynamic plain interpolation is rejected.
	unrelatedUnits := []authoredUnit{
		{path: "other.md", text: "See " + plain, fixture: false},
		{path: "rule.yaml", text: plain, fixture: true},
	}

	run := func(t *testing.T, src string, vars map[string]any) []string {
		t.Helper()
		tpl, err := pongoplain.Compile(src)
		if err != nil {
			t.Fatalf("Compile(%q): %v", src, err)
		}
		audit := newRenderedCallAudit(unrelatedUnits, s.Names.KnownName, schemas)
		tracker := hoststate.NewCoverageTracker()
		tracker.ObserveOutputs(audit.observe)
		restore := tracker.Install()
		defer restore()
		if _, err := pongoplain.Execute(t.Context(), tpl, vars); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		return audit.violations()
	}

	// Dynamic plain call alone must NOT be credited by unrelatedUnits/fixtures.
	if got := run(t, "{{ plain }}", map[string]any{"plain": plain}); len(got) != 1 || !strings.Contains(got[0], "neither authored whole nor host-built") {
		t.Fatalf("dynamic plain with unrelated/fixture units: violations = %v, want rejection", got)
	}

	// Authored literal + sealed host + untrusted plain of the EXACT same call in one render:
	// authored and sealed pass, untrusted plain fails.
	mixedTpl := "Authored " + plain + " Host {{ sealed }} RepeatedHost {{ sealed }} Untrusted {{ plain }}"
	if got := run(t, mixedTpl, map[string]any{"sealed": sealed, "plain": plain}); len(got) != 1 || !strings.Contains(got[0], "neither authored whole nor host-built") {
		t.Fatalf("mixed authored+host+untrusted render: violations = %v, want single rejection for untrusted occurrence", got)
	}

	// Authored literal + repeated sealed host calls (no untrusted plain) pass cleanly.
	cleanMixedTpl := "Authored " + plain + " Host {{ sealed }} RepeatedHost {{ sealed }}"
	if got := run(t, cleanMixedTpl, map[string]any{"sealed": sealed}); len(got) != 0 {
		t.Fatalf("clean authored+repeated host render: violations = %v, want none", got)
	}

	// Missing / divergent observation (Item 45) must fail closed explicitly.
	audit := newRenderedCallAudit(nil, s.Names.KnownName, schemas)
	audit.observe("test.md", plain, pongoplain.OutputObservation{Observed: false, ObserveErr: "observer output diverged"})
	if got := audit.violations(); len(got) != 1 || !strings.Contains(got[0], "output observation failed") {
		t.Fatalf("Observed=false violations = %v, want explicit observation failure", got)
	}
}

// TestRenderedCallAuditRejectsUnspannedCopyAndSplitCalls proves that:
//   - unknown, restored, or transformed policy copy rendered without spans
//     never gains static or executable credit for a call it contains;
//   - a call split across static and dynamic template fragments is rejected
//     even when the dynamic argument is a sealed value or plain string.
func TestRenderedCallAuditRejectsUnspannedCopyAndSplitCalls(t *testing.T) {
	s, err := LoadStock(t.Context())
	testutil.FailErr(t, "LoadStock", err)
	schemas := stockCallSchemas(s)
	sealed := hostsyntax.NewToolCall("recall", map[string]any{"query": "handle:1"}, false)
	plain := sealed.String()

	run := func(t *testing.T, src string, vars map[string]any) []string {
		t.Helper()
		tpl, err := pongoplain.Compile(src)
		if err != nil {
			t.Fatalf("Compile(%q): %v", src, err)
		}
		audit := newRenderedCallAudit(nil, s.Names.KnownName, schemas)
		tracker := hoststate.NewCoverageTracker()
		tracker.ObserveOutputs(audit.observe)
		restore := tracker.Install()
		defer restore()
		if _, err := pongoplain.Execute(t.Context(), tpl, vars); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		return audit.violations()
	}

	// Unknown/restored/transformed copy passed as plain strings (no spans)
	// into reject-style templates must never gain static or executable credit.
	rejectLike := "Blocked: {{ what }}\nFix: {{ fix }}"
	if got := run(t, rejectLike, map[string]any{"what": "Restored failure", "fix": "Run " + plain}); len(got) != 1 || !strings.Contains(got[0], "neither authored whole nor host-built") {
		t.Fatalf("unspanned restored/transformed copy: violations = %v, want rejection", got)
	}

	// A call split across static and dynamic fragments (partial overlap with
	// DynamicSpans) must never gain static or executable credit.
	if got := run(t, "`recall(query={{ arg }})`", map[string]any{"arg": `"handle:1"`}); len(got) != 1 || !strings.Contains(got[0], "neither authored whole nor host-built") {
		t.Fatalf("split static+dynamic call (arg): violations = %v, want rejection", got)
	}
	if got := run(t, "`recall({{ rest }}`", map[string]any{"rest": `query="handle:1")`}); len(got) != 1 || !strings.Contains(got[0], "neither authored whole nor host-built") {
		t.Fatalf("split static+dynamic call (rest): violations = %v, want rejection", got)
	}
}
