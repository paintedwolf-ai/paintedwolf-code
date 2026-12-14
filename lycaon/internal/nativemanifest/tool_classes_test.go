package nativemanifest_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The shipped class declarations load. Every execution_receipt member either
// starts a host process or polls work one started, and every retired class
// declaration names a retired tool with no live row.
func TestShippedToolClassesValidate(t *testing.T) {
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "nativemanifest.Load", err)
	known := func(tool string) bool {
		_, classified := cfg.Reversibility(tool)
		return cfg.HasTool(tool) || classified
	}
	testutil.FailErr(t, "ValidateToolClasses", cfg.ValidateToolClasses(known))
	retired := func(tool string) bool { _, ok := cfg.RetiredToolClasses[tool]; return ok }
	testutil.FailErr(t, "ValidateRetiredToolClasses", cfg.ValidateRetiredToolClasses(retired, known))
}

// A receipt class member that neither spawns nor polls, a retired declaration
// for a live tool, and an unknown retired class are each refused.
func TestToolClassDeclarationsRefuseInconsistentRows(t *testing.T) {
	known := func(tool string) bool { return tool == "run" || tool == "poll" || tool == "read" }
	retired := func(tool string) bool { return tool == "old" }
	base := func() nativemanifest.Config {
		return nativemanifest.Config{
			SpawnsProcess: []string{"run"},
			ToolClasses:   map[string][]string{"execution_receipt": {"run", "poll"}, "polls_work": {"poll"}},
		}
	}
	if err := base().ValidateToolClasses(known); err != nil {
		t.Fatalf("consistent classes refused: %v", err)
	}
	cfg := base()
	cfg.ToolClasses["execution_receipt"] = append(cfg.ToolClasses["execution_receipt"], "read")
	if cfg.ValidateToolClasses(known) == nil {
		t.Error("execution_receipt member that neither spawns nor polls was accepted")
	}
	cfg = base()
	cfg.RetiredToolClasses = map[string][]string{"run": {"polls_work"}}
	if cfg.ValidateRetiredToolClasses(retired, known) == nil {
		t.Error("retired classes for a live tool were accepted")
	}
	cfg.RetiredToolClasses = map[string][]string{"old": {"no_such_class"}}
	if cfg.ValidateRetiredToolClasses(retired, known) == nil {
		t.Error("an unknown retired class was accepted")
	}
	cfg.RetiredToolClasses = map[string][]string{"old": {"polls_work"}}
	testutil.FailErr(t, "retired declaration", cfg.ValidateRetiredToolClasses(retired, known))
}
