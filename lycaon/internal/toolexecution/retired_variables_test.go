package toolexecution

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// FP02 acceptance & 002-kickoff-reviewed.md:
// Compound programs and pipeline stages that expand a retired variable refuse
// with ROOT_NOT_ATTACHED before any effect across command, verify, and
// terminal_open, preserving requested args for display, while active variables
// ($my_app_2) pass through.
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

	b := &Boundary{}
	for _, toolName := range []string{"command", "verify", "terminal_open"} {
		t.Run(toolName+"/compound", func(t *testing.T) {
			tc := makeTC()
			cmdStr := "touch " + marker + ` && cat "$my_app/config.json"`
			orig := map[string]any{"command": cmdStr}
			handlerRan := false
			_, err := b.expandCommandOperands(context.Background(), toolName, "coordinator", orig, &tc)
			if err == nil {
				handlerRan = true
				t.Fatalf("%s compound retired-variable command was not refused", toolName)
			}
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != tools.RootNotAttachedCode {
				t.Fatalf("%s err = %v; want ToolReject %s", toolName, err, tools.RootNotAttachedCode)
			}
			if inCmd, _ := rej.Data["address_in_command"].(bool); !inCmd {
				t.Fatalf("%s address_in_command = %v; want true", toolName, rej.Data["address_in_command"])
			}
			vars, _ := rej.Data["attached_folder_variables"].([]string)
			if !slices.Contains(vars, "$my_app_2 (session folder)") || !slices.Contains(vars, "$scratch") || !slices.Contains(vars, "$output") {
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
			_, err := b.expandCommandOperands(context.Background(), toolName, "coordinator", orig, &tc)
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != tools.RootNotAttachedCode {
				t.Fatalf("%s pipeline err = %v; want ToolReject %s", toolName, err, tools.RootNotAttachedCode)
			}
			if inCmd, _ := rej.Data["address_in_command"].(bool); !inCmd {
				t.Fatalf("%s pipeline address_in_command = %v; want true", toolName, rej.Data["address_in_command"])
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("%s pipeline marker file was created before refusal!", toolName)
			}
		})

		t.Run(toolName+"/compound_unset_still_refuses_before_marker", func(t *testing.T) {
			tc := makeTC()
			cmdStr := "touch " + marker + ` && unset my_app && echo "$my_app"`
			orig := map[string]any{"command": cmdStr}
			_, err := b.expandCommandOperands(context.Background(), toolName, "coordinator", orig, &tc)
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != tools.RootNotAttachedCode {
				t.Fatalf("%s unset+expand err = %v; want ToolReject %s", toolName, err, tools.RootNotAttachedCode)
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("%s marker file was created before refusal!", toolName)
			}
		})

		t.Run(toolName+"/active_neighbor_allowed", func(t *testing.T) {
			tc := makeTC()
			orig := map[string]any{"command": `cat "$my_app_2/config.json"`}
			got, err := b.expandCommandOperands(context.Background(), toolName, "coordinator", orig, &tc)
			if err != nil {
				t.Fatalf("%s active neighbor $my_app_2 was refused: %v", toolName, err)
			}
			if got["command"] != `cat "$my_app_2/config.json"` {
				t.Fatalf("%s command = %q", toolName, got["command"])
			}
		})
	}
}
