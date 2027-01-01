package toolexecution

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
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

	for _, tool := range []string{"command", "terminal_open"} {
		for _, tcCase := range retiredCases {
			entered := false
			reg := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register "+tool, reg.Register(tool, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
				entered = true
				_ = os.WriteFile(marker, []byte("ran"), 0o600)
				return "ok", nil
			}))
			exec := NewExecutor(toolstest.OpenPolicy{}, reg, "implement")
			tctx := tools.ToolContext{
				Invocation: tools.Invocation{Contract: catalogContract(t, tool)},
				Identity:   tools.InvocationIdentity{SessionID: "s1", ToolCallID: "c1", ProjectID: "p1", Agent: "implement"},
				Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Label: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
				Host:       tools.InvocationHost{SessionScratchDir: scratch},
			}
			args := map[string]any{"command": tcCase.command, "observe": "screen"}
			_, err := exec.Invoke(t.Context(), tool, args, tctx)
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.CommandScratchOperandRetired {
				t.Fatalf("%s %q: err = %v, want %s", tool, tcCase.command, err, policycode.CommandScratchOperandRetired)
			}
			wantSucc := tcCase.wantSucc
			if tool == "terminal_open" {
				wantSucc = "." + strings.TrimPrefix(wantSucc, `"$scratch"`)
			}
			if reject.Data["retired_word"] != tcCase.wantWord || reject.Data["successor_word"] != wantSucc {
				t.Fatalf("%s %q: reject.Data = %+v, want retired_word=%q successor_word=%q", tool, tcCase.command, reject.Data, tcCase.wantWord, wantSucc)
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
		if !errors.As(err, &reject) || reject.Code != policycode.CommandScratchOperandRetired {
			t.Fatalf("Invoke(%q): err=%v, want %q", tcCase.command, err, policycode.CommandScratchOperandRetired)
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
		if !errors.As(err, &reject) || reject.Code != policycode.CommandScratchOperandRetired {
			t.Fatalf("applyPreInvokeBoundary(%q): err=%v, want %q", tcCase.command, err, policycode.CommandScratchOperandRetired)
		}
	}
}

func TestFP02RetiredVariableRefusesBeforeEffectAcrossAllThreeTools(t *testing.T) {
	for _, toolName := range []string{"command", "terminal_open"} {
		t.Run(toolName+"/compound", func(t *testing.T) {
			host := newRetiredVariableHost(t)
			cmdStr := "touch " + host.marker + ` && cat "$my_app/config.json"`
			orig := map[string]any{"command": cmdStr}
			rej := host.refuse(t, toolName, orig)
			if inCmd, _ := rej.Data["address_in_command"].(bool); !inCmd {
				t.Fatalf("%s address_in_command = %v; want true", toolName, rej.Data["address_in_command"])
			}
			vars, _ := rej.Data["attached_folder_variables"].([]string)
			if !slices.Contains(vars, "$my_app_2 (session folder)") || !slices.Contains(vars, "$scratch") || slices.Contains(vars, "$output") == (toolName == "terminal_open") {
				t.Fatalf("%s attached_folder_variables = %v", toolName, vars)
			}
			if slices.Contains(vars, "$my_app") {
				t.Fatalf("%s attached_folder_variables must not include retired $my_app: %v", toolName, vars)
			}
			if orig["command"] != cmdStr {
				t.Fatalf("%s requested command mutated: %q", toolName, orig["command"])
			}
		})

		t.Run(toolName+"/pipeline_stages", func(t *testing.T) {
			host := newRetiredVariableHost(t)
			rej := host.refuse(t, toolName, map[string]any{
				"command": "touch " + host.marker + ` | cat "$my_app/config.json"`,
			})
			if inCmd, _ := rej.Data["address_in_command"].(bool); !inCmd {
				t.Fatalf("%s pipeline address_in_command = %v; want true", toolName, rej.Data["address_in_command"])
			}
		})

		t.Run(toolName+"/compound_unset_still_refuses_before_marker", func(t *testing.T) {
			host := newRetiredVariableHost(t)
			host.refuse(t, toolName, map[string]any{"command": "touch " + host.marker + ` && unset my_app && echo "$my_app"`})
		})

		t.Run(toolName+"/active_neighbor_allowed", func(t *testing.T) {
			host := newRetiredVariableHost(t)
			orig := map[string]any{"command": `cat "$my_app_2/config.json"`}
			got, err := host.invoke(t, toolName, orig)
			if err != nil {
				t.Fatalf("%s active neighbor $my_app_2 was refused: %v", toolName, err)
			}
			if got == nil {
				t.Fatalf("%s active neighbor $my_app_2 did not reach handler", toolName)
			}
			// The host resolves the address for a command; a terminal's shell
			// resolves it itself.
			want := `cat "$my_app_2/config.json"`
			if toolName != "terminal_open" {
				want = `cat "` + filepath.Join(host.attached, "config.json") + `"`
			}
			if got["command"] != want {
				t.Fatalf("%s command = %q, want %q", toolName, got["command"], want)
			}
			if orig["command"] != `cat "$my_app_2/config.json"` {
				t.Fatalf("%s requested command mutated: %q", toolName, orig["command"])
			}
		})
	}
}

// retiredVariableHost is a session that lost its folder $my_app and kept $my_app_2.
type retiredVariableHost struct {
	attached string
	marker   string
	call     tools.ToolContext
}

func newRetiredVariableHost(t *testing.T) retiredVariableHost {
	t.Helper()
	const projectID = "proj-fp02-exec"
	attached := t.TempDir()
	app1 := projectroot.RootRef{ID: "r1", Label: "my.app", Variable: "my_app", Path: t.TempDir(), IsPrimary: true}
	app2 := projectroot.RootRef{ID: "r2", Label: "my-app", Variable: "my_app_2", Path: attached}

	var history projectroot.History
	history.Record(projectID, []projectroot.RootRef{app1, app2}, []projectroot.RootRef{app2})

	app2.IsPrimary = true
	return retiredVariableHost{
		attached: attached,
		marker:   filepath.Join(attached, "marker.txt"),
		call: tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: projectID, SessionID: "sess-1"},
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{app2},
				ActiveRootID: app2.ID,
				RootHistory:  history.View(projectID),
			},
			Host: tools.InvocationHost{
				SessionScratchDir: t.TempDir(),
				SessionOutputDir:  t.TempDir(),
			},
		},
	}
}

// invoke returns the arguments that reached the handler, nil if none did.
func (h retiredVariableHost) invoke(t *testing.T, toolName string, args map[string]any) (map[string]any, error) {
	t.Helper()
	var reached map[string]any
	reg := tools.NewDefaultRegistry()
	contract, _ := toolcontract.Lookup(toolName)
	testutil.FailErr(t, "register "+toolName, reg.RegisterDefinition(tools.Definition{
		Meta:     tools.ToolMeta{Name: toolName, ArgsSchema: map[string]any{"type": "object"}},
		Contract: contract,
		Handler: func(_ context.Context, got map[string]any, _ tools.ToolContext) (string, error) {
			reached = got
			return "ran", nil
		},
	}))
	_, err := NewExecutor(toolstest.OpenPolicy{}, reg, "implement").Invoke(context.Background(), toolName, args, h.call)
	return reached, err
}

func (h retiredVariableHost) refuse(t *testing.T, toolName string, args map[string]any) *toolrejection.ToolReject {
	t.Helper()
	reached, err := h.invoke(t, toolName, args)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != policycode.RootNotAttached {
		t.Fatalf("%s err = %v; want ToolReject %s", toolName, err, policycode.RootNotAttached)
	}
	if reached != nil {
		t.Fatalf("%s handler ran before the refusal", toolName)
	}
	return rej
}
