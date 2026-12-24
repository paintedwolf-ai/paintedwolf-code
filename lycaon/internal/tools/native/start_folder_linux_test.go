package native

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
)

// A command and a terminal refused their folder say so as the cwd refusal, and
// their program did not run.
func TestAFolderTheSandboxHidesIsReportedAsTheCwd(t *testing.T) {
	base := t.TempDir()
	started := filepath.Join(base, "started")
	var tc tools.ToolContext
	f := programtest.New(t, programtest.Options{Context: func(dir string, current *tools.ToolContext) {
		current.Host.SessionScratchDir, current.Host.HostDataDir = base, t.TempDir()
		tc = *current
	}})
	hidden := filepath.Join(f.Dir, "hidden")
	testutil.FailErr(t, "create hidden folder", os.Mkdir(hidden, 0o700))
	t.Setenv("LYCAON_SANDBOX_DENY_READ", hidden)
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register terminal tools", RegisterTerminalSessionTools(registry, f.Background))

	line := "/bin/sh -c 'echo started > \"$1\"' sh " + started
	_, commandErr := f.CallArgs(t, t.Context(), map[string]any{"command": "external -- " + line, "cwd": "hidden"})
	_, terminalErr := registry.Run(t.Context(), terminal.OpenToolName, map[string]any{"command": line, "cwd": "hidden"}, tc)
	for tool, err := range map[string]error{"command": commandErr, "terminal": terminalErr} {
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.CwdOutOfScope {
			t.Errorf("%s refusal = %v, want %s", tool, err, policycode.CwdOutOfScope)
		}
	}
	if _, err := os.Stat(started); err == nil {
		t.Error("a program ran without its folder")
	}
}
