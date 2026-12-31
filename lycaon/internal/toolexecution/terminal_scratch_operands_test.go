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
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	scratchDir := t.TempDir()
	outputDir := t.TempDir()
	marker := filepath.Join(dir2, "marker.txt")

	app1 := projectroot.RootRef{ID: "r1", Label: "my.app", Variable: "my_app", Path: dir1, IsPrimary: true}
	app2 := projectroot.RootRef{ID: "r2", Label: "my-app", Variable: "my_app_2", Path: dir2}

	var history projectroot.History
	const projectID = "proj-fp02-exec"
	history.Record(projectID, []projectroot.RootRef{app1, app2}, []projectroot.RootRef{app2})

	app2Primary := app2
	app2Primary.IsPrimary = true

	makeTC := func() tools.ToolContext {
		return tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: projectID, SessionID: "sess-1"},
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{app2Primary},
				ActiveRootID: app2Primary.ID,
				RootHistory:  history.View(projectID),
			},
			Host: tools.InvocationHost{
				SessionScratchDir: scratchDir,
				SessionOutputDir:  outputDir,
			},
		}
	}

	newExecutor := func(t *testing.T, toolName string, handler tools.ToolHandler) *Executor {
		t.Helper()
		reg := tools.NewDefaultRegistry()
		contract, _ := toolcontract.Lookup(toolName)
		testutil.FailErr(t, "register "+toolName, reg.RegisterDefinition(tools.Definition{
			Meta:     tools.ToolMeta{Name: toolName, ArgsSchema: map[string]any{"type": "object"}},
			Contract: contract,
			Handler:  handler,
		}))
		return NewExecutor(nil, reg, "coordinator")
	}

	for _, toolName := range []string{"command", "verify", "terminal_open"} {
		t.Run(toolName+"/compound", func(t *testing.T) {
			tc := makeTC()
			cmdStr := "touch " + marker + ` && cat "$my_app/config.json"`
			orig := map[string]any{"command": cmdStr}
			handlerRan := false
			executor := newExecutor(t, toolName, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				handlerRan = true
				_ = os.WriteFile(marker, []byte("ran"), 0o600)
				return "ran", nil
			})
			_, err := executor.Invoke(context.Background(), toolName, orig, tc)
			if err == nil {
				t.Fatalf("%s compound retired-variable command was not refused", toolName)
			}
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != policycode.RootNotAttached {
				t.Fatalf("%s err = %v; want ToolReject %s", toolName, err, policycode.RootNotAttached)
			}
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
			if handlerRan {
				t.Fatal("handler must not run")
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("%s marker file was created before refusal!", toolName)
			}
		})

		t.Run(toolName+"/pipeline_stages", func(t *testing.T) {
			tc := makeTC()
			orig := map[string]any{
				"pipeline": []any{"touch " + marker, `cat "$my_app/config.json"`},
			}
			handlerRan := false
			executor := newExecutor(t, toolName, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				handlerRan = true
				_ = os.WriteFile(marker, []byte("ran"), 0o600)
				return "ran", nil
			})
			_, err := executor.Invoke(context.Background(), toolName, orig, tc)
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != policycode.RootNotAttached {
				t.Fatalf("%s pipeline err = %v; want ToolReject %s", toolName, err, policycode.RootNotAttached)
			}
			if inCmd, _ := rej.Data["address_in_command"].(bool); !inCmd {
				t.Fatalf("%s pipeline address_in_command = %v; want true", toolName, rej.Data["address_in_command"])
			}
			if handlerRan {
				t.Fatal("handler must not run for pipeline stages")
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("%s pipeline marker file was created before refusal!", toolName)
			}
		})

		t.Run(toolName+"/compound_unset_still_refuses_before_marker", func(t *testing.T) {
			tc := makeTC()
			cmdStr := "touch " + marker + ` && unset my_app && echo "$my_app"`
			orig := map[string]any{"command": cmdStr}
			handlerRan := false
			executor := newExecutor(t, toolName, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				handlerRan = true
				_ = os.WriteFile(marker, []byte("ran"), 0o600)
				return "ran", nil
			})
			_, err := executor.Invoke(context.Background(), toolName, orig, tc)
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != policycode.RootNotAttached {
				t.Fatalf("%s unset+expand err = %v; want ToolReject %s", toolName, err, policycode.RootNotAttached)
			}
			if handlerRan {
				t.Fatal("handler must not run for compound unset")
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("%s marker file was created before refusal!", toolName)
			}
		})

		t.Run(toolName+"/active_neighbor_allowed", func(t *testing.T) {
			tc := makeTC()
			orig := map[string]any{"command": `cat "$my_app_2/config.json"`}
			var gotCmd any
			handlerRan := false
			executor := newExecutor(t, toolName, func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
				handlerRan = true
				gotCmd = args["command"]
				return "ok", nil
			})
			if _, err := executor.Invoke(context.Background(), toolName, orig, tc); err != nil {
				t.Fatalf("%s active neighbor $my_app_2 was refused: %v", toolName, err)
			}
			if !handlerRan {
				t.Fatalf("%s active neighbor $my_app_2 did not reach handler", toolName)
			}
			// The host resolves the address for a command; a terminal's shell
			// resolves it itself.
			want := `cat "$my_app_2/config.json"`
			if toolName != "terminal_open" {
				want = `cat "` + filepath.Join(dir2, "config.json") + `"`
			}
			if gotCmd != want {
				t.Fatalf("%s command = %q, want %q", toolName, gotCmd, want)
			}
			if orig["command"] != `cat "$my_app_2/config.json"` {
				t.Fatalf("%s requested command mutated: %q", toolName, orig["command"])
			}
		})
	}
}
