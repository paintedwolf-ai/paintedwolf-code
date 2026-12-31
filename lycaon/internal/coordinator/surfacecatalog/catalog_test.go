package surfacecatalog

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/llm/turnclass"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestBundledCatalogLoadableSurfacesCarryRequestTools(t *testing.T) {
	catalog, err := Load()
	testutil.FailErr(t, "load coordinator surfaces", err)
	for _, id := range catalog.SurfaceIDs() {
		row, rowErr := catalog.Surface(id)
		testutil.FailErr(t, "load coordinator surface", rowErr)
		if len(row.Loadable) == 0 {
			continue
		}
		if !contains(row.Floor, "request_tools") {
			t.Fatalf("surface %q loads tools without request_tools", id)
		}
		if len(row.LoadableTools()) == 0 {
			t.Fatalf("surface %q names loadable entries that expand to nothing", id)
		}
	}
}

func TestBundledInvestigateLoadsEveryCapabilityItNames(t *testing.T) {
	catalog, err := Load()
	testutil.FailErr(t, "load coordinator surfaces", err)
	row, err := catalog.Surface("implement_investigate")
	testutil.FailErr(t, "implement_investigate", err)
	for _, want := range []string{"restore_version", "capture_page", "web_search", "secret_generate"} {
		if !contains(row.LoadableTools(), want) {
			t.Fatalf("implement_investigate loadable tools lack %s", want)
		}
	}
	for _, floor := range []string{"command", "task", "answer_decision", "worker_cancel", "wait", "request_tools", "source_history"} {
		if !contains(row.Floor, floor) {
			t.Fatalf("implement_investigate floor lacks %s", floor)
		}
	}
}

func TestCatalogRejectsAmbiguousPlacement(t *testing.T) {
	configtest.Only(t, map[config.Rel]string{config.CoordinatorSurface: `
test:
  mode_ref: test
  turn_class: orchestration
  exit: none
  floor: [request_tools, scan_list]
  loadable: [scan_list, scan_query]
no_folder_allowlist:
  floor: [request_tools]
`})
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "both on the floor and loadable") {
		t.Fatalf("Load error = %v", err)
	}
}

func TestCatalogRejectsUnreachableLoadableTools(t *testing.T) {
	configtest.Only(t, map[config.Rel]string{config.CoordinatorSurface: `
test:
  mode_ref: test
  turn_class: orchestration
  exit: none
  floor: [recall]
  loadable: [scan_list]
no_folder_allowlist:
  floor: [recall]
`})
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "require request_tools on the floor") {
		t.Fatalf("Load error = %v", err)
	}
}

func TestCatalogRejectsLoadableRootlessFloor(t *testing.T) {
	configtest.Only(t, map[config.Rel]string{config.CoordinatorSurface: `
test:
  mode_ref: test
  turn_class: orchestration
  exit: none
  floor: [recall]
no_folder_allowlist:
  floor: [recall, request_tools]
  loadable: [scan_list]
`})
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "carries only a floor") {
		t.Fatalf("Load error = %v", err)
	}
}

func TestCatalogFollowsASourceThatIsNotEmbedded(t *testing.T) {
	bundled, err := Load()
	testutil.FailErr(t, "load coordinator surfaces", err)
	surface := func(id string) *fstest.MapFile {
		return &fstest.MapFile{Mode: 0o644, Data: []byte(id + `:
  mode_ref: test
  turn_class: orchestration
  exit: none
  floor: [recall]
no_folder_allowlist:
  floor: [recall]
`)}
	}
	path := config.CoordinatorSurface.String()
	tree := fstest.MapFS{}
	restore := config.UseFS(tree)
	defer restore()
	for _, id := range []string{"first", "edited_in_place"} {
		tree[path] = surface(id)
		staged, loadErr := Load()
		testutil.FailErr(t, "load staged surfaces", loadErr)
		if _, rowErr := staged.Surface(id); rowErr != nil {
			t.Fatalf("staged catalog lacks %s: %v", id, rowErr)
		}
	}
	restore()
	again, err := Load()
	testutil.FailErr(t, "reload coordinator surfaces", err)
	if got, want := again.SurfaceIDs(), bundled.SurfaceIDs(); !slices.Equal(got, want) {
		t.Fatalf("surfaces after restore = %v, want %v", got, want)
	}
}

func TestCatalogRejectsDuplicateTrimmedSurfaceID(t *testing.T) {
	configtest.Only(t, map[config.Rel]string{config.CoordinatorSurface: `
demo:
  mode_ref: demo
  turn_class: orchestration
  exit: none
  floor: [recall]
"demo ":
  mode_ref: demo
  turn_class: orchestration
  exit: none
  floor: [recall]
no_folder_allowlist:
  floor: [recall]
`})
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("Load error = %v, want duplicate surface id error", err)
	}
}

func TestBundledSurfacesOfferNoCommandOperation(t *testing.T) {
	catalog, err := Load()
	testutil.FailErr(t, "load coordinator surfaces", err)
	operations, err := toolcontract.CommandOperations()
	testutil.FailErr(t, "command operations", err)
	if len(operations) == 0 {
		t.Fatal("catalog declares no command operations")
	}
	for _, id := range catalog.SurfaceIDs() {
		row, rowErr := catalog.Surface(id)
		testutil.FailErr(t, "load coordinator surface", rowErr)
		for _, name := range append(row.FloorTools(), row.LoadableTools()...) {
			if toolcontract.IsCommandOperation(name) {
				t.Fatalf("surface %q offers command operation %q", id, name)
			}
		}
	}
}

func TestCatalogRejectsCommandOperations(t *testing.T) {
	for name, placement := range map[string]string{
		"floor":    "floor: [request_tools, read]",
		"loadable": "floor: [request_tools]\n  loadable: [git_log]",
	} {
		configtest.Only(t, map[config.Rel]string{config.CoordinatorSurface: "test:\n  mode_ref: test\n  turn_class: orchestration\n  " + placement + "\nno_folder_allowlist:\n  floor: [recall]\n"})
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "runs only through command") {
			t.Fatalf("%s: Load error = %v", name, err)
		}
	}
}

func TestCatalogAdmitsExactlyTheDeclaredTurnClasses(t *testing.T) {
	values := append(turnclass.All(), "", "unknown_class")
	for _, value := range values {
		configtest.Only(t, map[config.Rel]string{config.CoordinatorSurface: "test:\n  mode_ref: test\n  exit: none\n  turn_class: \"" + string(value) + "\"\n  floor: [recall]\nno_folder_allowlist:\n  floor: [recall]\n"})
		catalog, err := Load()
		if got, want := err == nil, turnclass.Valid(value); got != want {
			t.Fatalf("turn_class %q: loaded=%v want %v (err %v)", value, got, want, err)
		}
		if err == nil {
			row, rowErr := catalog.Surface("test")
			testutil.FailErr(t, "surface", rowErr)
			if row.TurnClass != value {
				t.Fatalf("turn_class %q decoded as %q", value, row.TurnClass)
			}
		}
	}
}

func contains(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

// AC-MID-19: the surfaces that publish tool-step text, by name.
func TestPublishingSurfaces(t *testing.T) {
	catalog, err := Load()
	testutil.FailErr(t, "load", err)
	want := map[string]bool{}
	for _, id := range []string{
		"implement_routing", "implement_dispatch", "orchestrate_plan", "recon_reconcile", "implement_overlay_promote",
		"implement_overlay_review", "implement_investigate", "implement_park", "workflow_compose", "plan_stub", "plan_research", "plan_approve",
		"plan_review", "survey_execute", "review_adjudicate", "decision_adjudicate", "await_user", "await_host",
		"plan_execute", "observe_investigate", "observe_plan", NoFolderAllowlistID,
	} {
		want[id] = true
	}
	for _, id := range catalog.SurfaceIDs() {
		row, err := catalog.Surface(id)
		testutil.FailErr(t, id, err)
		if row.PublishesMidTurnText != want[id] {
			t.Errorf("%s publishes = %v, want %v", id, row.PublishesMidTurnText, want[id])
		}
	}
	for _, id := range []string{"implement_synthesis", "observe_synthesis"} {
		if row, err := catalog.Surface(id); err != nil || row.PublishesMidTurnText {
			t.Errorf("%s must keep tool-step text private: %+v, %v", id, row, err)
		}
	}
}

func TestCommandSurfacesCanInspectContinuations(t *testing.T) {
	catalog, err := Load()
	testutil.FailErr(t, "load command surfaces", err)
	for _, id := range catalog.SurfaceIDs() {
		row, err := catalog.Surface(id)
		testutil.FailErr(t, "read command surface", err)
		if !contains(row.FloorTools(), "command") && !contains(row.LoadableTools(), "command") {
			continue
		}
		if !contains(row.FloorTools(), "command_output") && !contains(row.LoadableTools(), "command_output") {
			t.Errorf("%s cannot read a running program's output", id)
		}
	}
}

// Every coordinator surface that runs commands lets the reader stop its own
// jobs, whatever effect classes the surface withholds.
func TestCommandSurfacesCanStopTheirJobs(t *testing.T) {
	catalog, err := Load()
	testutil.FailErr(t, "load command surfaces", err)
	profile := toolcontract.AllCommandEffects() | toolcontract.AllCommandTokens()
	language, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command language", err)
	kill := slices.IndexFunc(language.Commands, func(spec toolcontract.CommandSpecification) bool { return spec.Name == "kill" })
	stop, err := language.Commands[kill].Effects[0].CommandEffects(nil)
	testutil.FailErr(t, "compile kill effects", err)
	for _, id := range catalog.SurfaceIDs() {
		row, err := catalog.Surface(id)
		testutil.FailErr(t, "read command surface", err)
		if !contains(row.FloorTools(), "command") && !contains(row.LoadableTools(), "command") {
			continue
		}
		effects, err := RestrictCommandEffects(profile, id)
		testutil.FailErr(t, "restrict "+id, err)
		if !effects.Allows(stop) {
			t.Errorf("%s cannot stop its own job: %v", id, effects.Names())
		}
	}
}
