package toolexecution

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestRetiredScratchOperandsRefuseBeforeEffectInAllThreeTools(t *testing.T) {
	root, scratch := t.TempDir(), t.TempDir()
	marker := filepath.Join(root, "ran.marker")

	retiredCases := []struct {
		command  string
		wantWord string
		wantSucc string
	}{
		{"cat @scratch/notes.txt", "@scratch/notes.txt", `"$scratch"/notes.txt`},
		{"mkdir -p @scratch/x", "@scratch/x", `"$scratch"/x`},
		{"ls @Scratch", "@Scratch", `"$scratch"`},
		{"node @scratch/test-app.mjs", "@scratch/test-app.mjs", `"$scratch"/test-app.mjs`},
		{"echo hi > @scratch/out.txt", "@scratch/out.txt", `"$scratch"/out.txt`},
		{"touch " + marker + " && cat @scratch/notes.txt", "@scratch/notes.txt", `"$scratch"/notes.txt`},
		{"if true; then touch " + marker + " && echo hi > @scratch/out.txt; fi", "@scratch/out.txt", `"$scratch"/out.txt`},
	}

	plainCases := []string{
		`cat "@scratch/notes.txt"`,
		`cat '@scratch/notes.txt'`,
		`mkdir -p "@scratch/x"`,
		`ls "@Scratch"`,
		`node "@scratch/test-app.mjs"`,
		`echo hi > "@scratch/out.txt"`,
		`grep -e x@scratch/y z`,
		`ls @scratchpad`,
		`npm install @types/node`,
	}

	for _, tool := range []string{"command", "verify", "terminal_open"} {
		for _, tcCase := range retiredCases {
			entered := false
			reg := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register "+tool, reg.Register(tool, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
				entered = true
				_ = os.WriteFile(marker, []byte("ran"), 0o600)
				return "ok", nil
			}))
			exec := NewExecutor(nil, reg, "coordinator")
			tctx := tools.ToolContext{
				Invocation: tools.Invocation{Contract: catalogContract(t, tool)},
				Identity:   tools.InvocationIdentity{SessionID: "s1", ToolCallID: "c1", ProjectID: "p1", Agent: "coordinator"},
				Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Label: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
				Host:       tools.InvocationHost{SessionScratchDir: scratch},
			}
			args := map[string]any{"command": tcCase.command, "observe": "screen"}
			_, err := exec.Invoke(t.Context(), tool, args, tctx)
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != commandsurface.RetiredScratchOperandCode {
				t.Fatalf("%s %q: err = %v, want %s", tool, tcCase.command, err, commandsurface.RetiredScratchOperandCode)
			}
			if reject.Data["retired_word"] != tcCase.wantWord || reject.Data["successor_word"] != tcCase.wantSucc {
				t.Fatalf("%s %q: reject.Data = %+v, want retired_word=%q successor_word=%q", tool, tcCase.command, reject.Data, tcCase.wantWord, tcCase.wantSucc)
			}
			if entered {
				t.Fatalf("%s %q: handler ran despite pre-effect refusal", tool, tcCase.command)
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("%s %q: marker was created despite pre-effect refusal", tool, tcCase.command)
			}
			if args["command"] != tcCase.command {
				t.Fatalf("%s %q: requested command source mutated to %q", tool, tcCase.command, args["command"])
			}
		}

		for _, line := range plainCases {
			tctx := tools.ToolContext{
				Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Label: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
				Host:   tools.InvocationHost{SessionScratchDir: scratch},
			}
			args := map[string]any{"command": line, "observe": "screen"}
			got, err := (&Boundary{}).expandCommandOperands(t.Context(), tool, "coordinator", args, &tctx)
			testutil.FailErr(t, tool+" plain "+line, err)
			if got["command"] != line || got["observe"] != "screen" {
				t.Fatalf("%s %q: got = %+v, want unchanged command and options", tool, line, got)
			}
		}
	}
}

func TestRetiredScratchOperandRefusesInProgramEntryAndNativeOperation(t *testing.T) {
	root := t.TempDir()
	scratch := t.TempDir()
	marker := filepath.Join(root, "ran.marker")
	reg := tools.NewDefaultRegistry()
	contract, _ := toolcontract.Lookup("command")
	testutil.FailErr(t, "register command", reg.RegisterDefinition(tools.Definition{
		Meta:     tools.ToolMeta{Name: "command", ArgsSchema: map[string]any{"type": "object"}},
		Contract: contract,
		Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			_ = os.WriteFile(marker, []byte("ran"), 0o600)
			return "ran", nil
		},
	}))
	exec := NewExecutor(nil, reg, "coordinator")
	exec.programEntries = map[string]func(map[string]any) bool{"command": nil}

	for _, tcCase := range []struct {
		command   string
		wantWord  string
		wantFixTo string
	}{
		{command: `cat -n @scratch/report.txt`, wantWord: `@scratch/report.txt`, wantFixTo: `"$scratch"/report.txt`},
		{command: `ls -la @scratch/`, wantWord: `@scratch/`, wantFixTo: `"$scratch"/`},
		{command: `head -c 600 @scratch/body.json`, wantWord: `@scratch/body.json`, wantFixTo: `"$scratch"/body.json`},
		{command: `touch ` + marker + ` && cat -n @scratch/report.txt`, wantWord: `@scratch/report.txt`, wantFixTo: `"$scratch"/report.txt`},
	} {
		tctx := tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "root", Label: "root", Variable: "root", Path: root, IsPrimary: true}},
				ActiveRootID: "root",
			},
			Host: tools.InvocationHost{SessionScratchDir: scratch},
		}
		args := map[string]any{"command": tcCase.command}
		// 1. Live program-entry path (used by command/verify in the real sidecar).
		_, err := exec.Invoke(t.Context(), "command", args, tctx)
		if err == nil {
			t.Fatalf("Invoke(%q): expected COMMAND_SCRATCH_OPERAND_RETIRED", tcCase.command)
		}
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != commandsurface.RetiredScratchOperandCode {
			t.Fatalf("Invoke(%q): err=%v, want %q", tcCase.command, err, commandsurface.RetiredScratchOperandCode)
		}
		if reject.Data["retired_word"] != tcCase.wantWord || reject.Data["successor_word"] != tcCase.wantFixTo {
			t.Fatalf("Invoke(%q): data=%+v, want %q -> %q", tcCase.command, reject.Data, tcCase.wantWord, tcCase.wantFixTo)
		}
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Fatalf("Invoke(%q): marker created despite pre-effect refusal", tcCase.command)
		}
		// 2. Non-entry pre-invoke boundary path with NativeOperation set.
		tctx.Invocation.NativeOperation = &toolcontract.BoundOperation{}
		_, _, _, err = exec.applyPreInvokeBoundary(t.Context(), "command", "coordinator", args, tctx)
		if err == nil {
			t.Fatalf("applyPreInvokeBoundary(%q): expected COMMAND_SCRATCH_OPERAND_RETIRED", tcCase.command)
		}
		reject = nil
		if !errors.As(err, &reject) || reject.Code != commandsurface.RetiredScratchOperandCode {
			t.Fatalf("applyPreInvokeBoundary(%q): err=%v, want %q", tcCase.command, err, commandsurface.RetiredScratchOperandCode)
		}
	}
}
