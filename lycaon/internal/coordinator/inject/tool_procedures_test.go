package inject_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func testProcedureReader(t *testing.T, profileID string, offered []string) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load profiles", err)
	if mapped, err := prompts.ToolProfileForAgent(profileID); err == nil && mapped != "" {
		profileID = mapped
	}
	loaded := make(map[string]bool, len(offered))
	for _, name := range offered {
		loaded[name] = true
	}
	visible := offered
	if visible == nil {
		visible = []string{}
	}
	planService, err := recordrelations.WriteService(recordrelations.Plan)
	testutil.FailErr(t, "plan service", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:        profiles,
		RootCount:       1,
		WebSearch:       true,
		RecordsDatabase: `"$db/records.db"`,
		RecordServices:  []string{planService},
	}, prompts.TurnProjection{
		ProfileID: profileID,
		Plan:      readerLoadedPlan(toolsurface.Compile(offered, nil), loaded),
		Offered:   readerLoadedOffer(toolsurface.Compile(offered, nil), visible, loaded),
	})
	testutil.FailErr(t, "new reader", err)
	return reader
}

func TestToolProceduresRenderTheUnitsTheirOfferedToolsAttach(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	catalog, err := renderer.UnitCatalog()
	testutil.FailErr(t, "load instruction catalog", err)
	selection := promptunit.Selection{Host: promptunit.HostCoordinator, Held: map[string]bool{"command_external_exec": true, "plan.insert": true}}
	rendered := catalog.Rendered(selection)
	for _, id := range []string{"coordinator-progress-procedure", "visual-show-the-design"} {
		found := false
		for _, units := range rendered {
			for _, unit := range units {
				found = found || unit.ID == id
			}
		}
		if !found {
			t.Fatalf("offered tools did not render unit %q", id)
		}
	}
	block, err := inject.RenderToolProceduresBlock(
		t.Context(), renderer, "session",
		testProcedureReader(t, prompts.CoordinatorProfileID, []string{"command", "update_progress"}),
	)
	testutil.FailErr(t, "render tool procedures block", err)
	if !strings.Contains(block, "Snapshot the running UI") || !strings.Contains(block, "Snapshot the terminal") {
		t.Fatalf("rendered tool procedures block missing visual snapshot checklist cue: %q", block)
	}
}

func TestToolProcedureUnitsAreTheUnitsTheBlockRenders(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	catalog, err := renderer.UnitCatalog()
	testutil.FailErr(t, "load instruction catalog", err)
	offered := []string{"command", "update_progress"}
	reader := testProcedureReader(t, prompts.CoordinatorProfileID, offered)
	units, err := inject.ToolProcedureUnits(renderer, reader)
	testutil.FailErr(t, "list rendered units", err)
	sel := reader.Selection()
	sel.Mode = ""
	want := catalog.Rendered(sel)
	count := 0
	for _, slotUnits := range want {
		count += len(slotUnits)
	}
	if len(units) != count || count == 0 {
		t.Fatalf("units = %d, rendered = %d", len(units), count)
	}
	attached := 0
	for _, unit := range units {
		if len(unit.Attaches) > 0 {
			attached++
			if !unit.AttachedTo(sel.Held) {
				t.Fatalf("unit %q attaches none of the held entries", unit.ID)
			}
		}
	}
	if attached == 0 {
		t.Fatal("no unit attached to the offered tools")
	}
	worker, err := inject.ToolProcedureUnits(renderer, testProcedureReader(t, "implementer", nil))
	testutil.FailErr(t, "list worker units", err)
	for _, unit := range worker {
		if len(unit.Attaches) > 0 || !unit.HostsFor(promptunit.HostWorker) {
			t.Fatalf("worker render with no tools included %q", unit.ID)
		}
	}
}

func TestToolProcedureInputsTracksRenderedProcedureFactInputsAndExcludesUnrelatedTools(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	baseReader := testProcedureReader(t, prompts.CoordinatorProfileID, []string{"command", "update_progress"})
	baseInputs, err := inject.ToolProcedureInputs(t.Context(), renderer, baseReader, baseReader.Offered())
	testutil.FailErr(t, "base ToolProcedureInputs", err)
	if slices.Contains(baseInputs, "task") {
		t.Fatalf("base inputs unexpectedly contain unoffered task: %v", baseInputs)
	}

	// Offering task participates in coordinator-progress-procedure via progress_gated_tools.
	withTaskReader := testProcedureReader(t, prompts.CoordinatorProfileID, []string{"command", "update_progress", "task"})
	withTaskInputs, err := inject.ToolProcedureInputs(t.Context(), renderer, withTaskReader, withTaskReader.Offered())
	testutil.FailErr(t, "with-task ToolProcedureInputs", err)
	if !slices.Contains(withTaskInputs, "task") {
		t.Fatalf("with-task inputs = %v, want task included", withTaskInputs)
	}

	// Offering an unrelated tool (web_search) does not participate in any rendered procedures unit.
	withUnrelatedReader := testProcedureReader(t, prompts.CoordinatorProfileID, []string{"command", "update_progress", "web_search"})
	withUnrelatedInputs, err := inject.ToolProcedureInputs(t.Context(), renderer, withUnrelatedReader, withUnrelatedReader.Offered())
	testutil.FailErr(t, "with-unrelated ToolProcedureInputs", err)
	if slices.Contains(withUnrelatedInputs, "web_search") {
		t.Fatalf("unrelated tool web_search must not enter ToolProcedureInputs: %v", withUnrelatedInputs)
	}
}

func TestToolProcedureInputsExcludesUnrelatedListsAndInactiveBranches(t *testing.T) {
	mod := configlayout.FindModuleRoot()
	newRendererWithUnit := func(tmpl string) *prompts.InjectRenderer {
		t.Helper()
		engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: mod})
		testutil.FailErr(t, "register procedure unit", engine.Register("units/coordinator-progress-procedure", tmpl))
		return prompts.NewInjectRenderer(engine)
	}
	makeReader := func(sessionMode string, readGlobs []string, offered []string) prompts.Reader {
		t.Helper()
		profiles, err := sandbox.LoadToolProfiles()
		testutil.FailErr(t, "load profiles", err)
		for i := range profiles {
			if profiles[i].ID == prompts.CoordinatorProfileID && readGlobs != nil {
				profiles[i].ReadGlobs = readGlobs
			}
		}
		loaded := make(map[string]bool, len(offered))
		for _, name := range offered {
			loaded[name] = true
		}
		plan := readerLoadedPlan(toolsurface.Compile(offered, nil), loaded)
		reader, err := prompts.NewReader(prompts.HostFacts{
			SessionMode: sessionMode,
			Profiles:    profiles,
			RootCount:   1,
			WebSearch:   true,
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			Plan:      plan,
			Offered:   readerLoadedOffer(plan, offered, loaded),
		})
		testutil.FailErr(t, "new reader", err)
		return reader
	}

	// (a) Unrelated []string fact containing an offered tool name must stay excluded.
	unrelatedListRenderer := newRendererWithUnit(`{% for g in read_globs %}{{ g }}{% endfor %}`)
	unrelatedListReader := makeReader("agent", []string{"web_search"}, []string{"update_progress", "web_search"})
	unrelatedInputs, err := inject.ToolProcedureInputs(t.Context(), unrelatedListRenderer, unrelatedListReader, unrelatedListReader.Offered())
	testutil.FailErr(t, "unrelated list ToolProcedureInputs", err)
	if slices.Contains(unrelatedInputs, "web_search") {
		t.Fatalf("tool name appearing in unrelated list read_globs must stay excluded: %v", unrelatedInputs)
	}

	// (b) Inactive template branch referencing a tool fact must stay excluded, while the active branch includes it.
	branchRenderer := newRendererWithUnit(`{% if session_mode == "ask" %}{% if profile_has_web_search %}ask-only web search{% endif %}{% endif %}`)
	inactiveReader := makeReader("agent", nil, []string{"update_progress", "web_search"})
	inactiveInputs, err := inject.ToolProcedureInputs(t.Context(), branchRenderer, inactiveReader, inactiveReader.Offered())
	testutil.FailErr(t, "inactive branch ToolProcedureInputs", err)
	if slices.Contains(inactiveInputs, "web_search") {
		t.Fatalf("inactive branch reference to profile_has_web_search must stay excluded: %v", inactiveInputs)
	}
	activeReader := makeReader("ask", nil, []string{"update_progress", "web_search"})
	activeInputs, err := inject.ToolProcedureInputs(t.Context(), branchRenderer, activeReader, activeReader.Offered())
	testutil.FailErr(t, "active branch ToolProcedureInputs", err)
	if !slices.Contains(activeInputs, "web_search") {
		t.Fatalf("active branch reference to profile_has_web_search must include web_search: %v", activeInputs)
	}
}

func TestToolProcedureInputsJudgesEachToolAlike(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	offered := []string{"command", "update_progress", "task", "web_search"}
	reader := testProcedureReader(t, prompts.CoordinatorProfileID, offered)
	together, err := inject.ToolProcedureInputs(t.Context(), renderer, reader, offered)
	testutil.FailErr(t, "judge the tools together", err)
	if len(together) == 0 || len(together) == len(offered) {
		t.Fatalf("participating = %v, want some of %v", together, offered)
	}
	for _, tool := range offered {
		alone, err := inject.ToolProcedureInputs(t.Context(), renderer, reader, []string{tool})
		testutil.FailErr(t, "judge "+tool, err)
		if slices.Contains(alone, tool) != slices.Contains(together, tool) || len(alone) > 1 {
			t.Fatalf("%s alone = %v, together = %v", tool, alone, together)
		}
	}
	unoffered, err := inject.ToolProcedureInputs(t.Context(), renderer, reader, []string{"terminal_open"})
	testutil.FailErr(t, "judge an unoffered tool", err)
	if len(unoffered) != 0 {
		t.Fatalf("unoffered tool participates: %v", unoffered)
	}
}

func TestToolProcedureInputsHonorsContextCancellation(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	reader := testProcedureReader(t, prompts.CoordinatorProfileID, []string{"command", "update_progress", "task"})
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	got, err := inject.ToolProcedureInputs(canceled, renderer, reader, reader.Offered())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ToolProcedureInputs with canceled context err = %v, want context.Canceled (got=%v)", err, got)
	}
}
