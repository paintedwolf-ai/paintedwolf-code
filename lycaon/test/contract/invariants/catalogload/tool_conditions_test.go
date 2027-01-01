package catalogload

import (
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Conditions that know only operations nobody can call are found, and so is a
// write condition that misses a tool.
func TestToolConditionFaults(t *testing.T) {
	t.Parallel()
	cfg, err := nativemanifest.Load()
	contractcheck.FailErr(t, "load native manifest", err)
	declared := func(ec conditions.EvalContext) (bool, error) {
		return ec.ChangesFiles || toolcontract.WritesFiles(ec.ToolName, ec.ToolArgs), nil
	}
	retired := func(ec conditions.EvalContext) (bool, error) { return cfg.HasOperation(ec.ToolName), nil }
	for name, tc := range map[string]struct {
		write, command conditions.ConditionFunc
		want           string
	}{
		"both current": {write: declared, command: func(ec conditions.EvalContext) (bool, error) { return ec.ToolName == toolcontract.ToolCommand, nil }},
		"a write condition by name": {write: func(ec conditions.EvalContext) (bool, error) {
			return toolcontract.WritesFiles(ec.ToolName, ec.ToolArgs), nil
		}, command: retired, want: "tool_is_command"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reg := conditions.NewRegistry()
			contractcheck.FailErr(t, "register the write condition", reg.Register("tool_is_write", tc.write))
			contractcheck.FailErr(t, "register the command condition", reg.Register("tool_is_command", tc.command))
			faults, err := toolConditionFaults(reg, cfg, []string{toolcontract.ToolCommand, toolcontract.ToolPython, "restore_version", "view_image"})
			contractcheck.FailErr(t, "compare the conditions", err)
			if tc.want == "" {
				if len(faults) != 0 {
					t.Fatalf("faults = %+v", faults)
				}
				return
			}
			found := map[string]bool{}
			for _, fault := range faults {
				found[fault.key] = true
			}
			if !found[tc.want] || !found[toolcontract.ToolCommand] || !found[toolcontract.ToolPython] {
				t.Fatalf("faults = %+v", faults)
			}
		})
	}
}
