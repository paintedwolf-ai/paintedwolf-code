//go:build !windows

package native

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
)

// startFolderDoors are the ways a program starts in the cwd of a call.
type startFolderDoors struct {
	*programtest.Fixture
	t        *testing.T
	drafts   *nativefixture.DiskDrafts
	tc       tools.ToolContext
	registry *tools.DefaultRegistry
	started  string
}

func newStartFolderDoors(t *testing.T) *startFolderDoors {
	t.Helper()
	scratch := t.TempDir()
	d := &startFolderDoors{t: t, drafts: &nativefixture.DiskDrafts{Blocked: map[string]string{}}, registry: tools.NewDefaultRegistry(), started: filepath.Join(scratch, "started")}
	d.Fixture = programtest.New(t, programtest.Options{Context: func(_ string, current *tools.ToolContext) {
		current.Host.SessionScratchDir, current.Host.HostDataDir = scratch, t.TempDir()
		current.Source.EditorDocuments = d.drafts
		current.Effects.Out = &tools.ToolInvocationOut{}
		d.tc = *current
	}})
	testutil.FailErr(t, "register terminal tools", RegisterTerminalSessionTools(d.registry, d.Background))
	_, err := d.Call(t, t.Context(), "true") // The fixture completes a call's context when it runs one.
	testutil.FailErr(t, "run a first call", err)
	return d
}

// start opens door in cwd and returns the refusal's code, or what came instead.
func (d *startFolderDoors) start(door, cwd string) string {
	args := map[string]any{"command": "/usr/bin/touch " + d.started, "cwd": cwd}
	var raw string
	var err error
	switch door {
	case "command":
		args["command"] = "external -- /usr/bin/touch " + d.started
		raw, err = d.CallArgs(d.t, d.t.Context(), args)
	case "terminal_capture", "snapshot_capture":
		args[door] = map[string]any{}
		boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{{ID: d.tc.Identity.Agent, Tools: map[string]bool{"command": true}}})
		raw, err = (&command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: boundary, Background: d.Background}).Run(d.t.Context(), args, d.tc)
	case "terminal":
		raw, err = d.registry.Run(d.t.Context(), terminal.OpenToolName, args, d.tc)
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return reject.Code.String()
	}
	if err != nil {
		return err.Error()
	}
	// A program that began reports a launch's refusal in its outcome.
	var outcome command.ProgramOutcome
	testutil.FailErr(d.t, "decode "+raw, json.Unmarshal([]byte(raw), &outcome))
	if outcome.Refusal == nil {
		return raw
	}
	return outcome.Refusal.Code
}

func (d *startFolderDoors) requireRefusal(door, got string, want policycode.Code) {
	d.t.Helper()
	if got != want.String() {
		d.t.Errorf("%s refusal = %s, want %s", door, got, want)
	}
	if _, err := os.Stat(d.started); err == nil {
		d.t.Errorf("%s ran its program without the folder", door)
	}
}

// Saving the person's drafts is the last thing a call does before it starts the
// program, so a folder removed there was there when the call was checked.
func TestAFolderGoneBeforeTheStartIsReportedAsTheCwd(t *testing.T) {
	for _, door := range []string{"command", "terminal_capture", "snapshot_capture", "terminal"} {
		t.Run(door, func(t *testing.T) {
			d := newStartFolderDoors(t)
			gone := filepath.Join(d.Dir, "gone")
			testutil.FailErr(t, "create start folder", os.Mkdir(gone, 0o700))
			d.drafts.OnSave = func() { testutil.FailErr(t, "remove start folder", os.RemoveAll(gone)) }
			d.requireRefusal(door, d.start(door, "gone"), policycode.CwdNotDirectory)
		})
	}
}

func TestAFolderTheSandboxHidesIsReportedAsTheCwd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Seatbelt decides on each path; the program starts and is refused there")
	}
	for _, door := range []string{"command", "terminal_capture", "snapshot_capture", "terminal"} {
		t.Run(door, func(t *testing.T) {
			d := newStartFolderDoors(t)
			hidden := filepath.Join(d.Dir, "hidden")
			testutil.FailErr(t, "create hidden folder", os.Mkdir(hidden, 0o700))
			t.Setenv("LYCAON_SANDBOX_DENY_READ", hidden)
			d.requireRefusal(door, d.start(door, "hidden"), policycode.CwdOutOfScope)
		})
	}
}
