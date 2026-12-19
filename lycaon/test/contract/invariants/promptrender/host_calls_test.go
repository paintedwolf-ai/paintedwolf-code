package promptrender

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// For every tool in the stock catalog:
//   - a call passed as a plain string in template inputs is rejected as
//     "neither authored whole nor host-built";
//   - the same call passed as a sealed hostsyntax.ToolCall is accepted;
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

	runRender := func(t *testing.T, input any) []string {
		t.Helper()
		tracker := hoststate.NewCoverageTracker()
		audit := newRenderedCallAudit(nil, s.Names.KnownName, stockCallSchemas(s))
		tracker.ObserveOutputs(audit.observe)
		ctx := tracker.TemplateRecordingContext(t.Context())
		restore := tracker.Install()
		defer restore()

		_, err := pongoplain.Execute(ctx, tpl, map[string]any{"call": input})
		testutil.FailErr(t, "execute template", err)
		return audit.violations()
	}

	for _, tool := range tools {
		if !s.Names.KnownName(tool) {
			continue
		}
		sealed := hostsyntax.NewToolCall(tool, nil, true)

		// Negative: plain string spliced into template inputs must be reported.
		gotPlain := runRender(t, sealed.String())
		if len(gotPlain) != 1 || !strings.Contains(gotPlain[0], "neither authored whole nor host-built") {
			t.Errorf("tool %s plain string: violations = %v, want single 'neither authored whole nor host-built'", tool, gotPlain)
		}

		// Positive: same call passed as a sealed hostsyntax.ToolCall must be accepted.
		if gotSealed := runRender(t, sealed); len(gotSealed) != 0 {
			t.Errorf("tool %s sealed ToolCall: violations = %v, want none", tool, gotSealed)
		}

		// Shapes never bypass call validation when the span parses as a tool call.
		invalidCallAsShape := hostsyntax.NewCallShape(tool + `(undeclared_audit_probe_arg="x")`)
		gotInvalidShape := runRender(t, invalidCallAsShape)
		if len(gotInvalidShape) != 1 || !strings.Contains(gotInvalidShape[0], "host-built call is rejected") {
			t.Errorf("tool %s CallShape with parseable invalid call: violations = %v, want 'host-built call is rejected'", tool, gotInvalidShape)
		}

		// A CallShape whose span the call parser classifies as an outline is accepted.
		outlineShape := hostsyntax.NewCallShape(tool + `({outline: UNQUOTED})`)
		if gotOutline := runRender(t, outlineShape); len(gotOutline) != 0 {
			t.Errorf("tool %s CallShape outline: violations = %v, want none", tool, gotOutline)
		}
	}
}
