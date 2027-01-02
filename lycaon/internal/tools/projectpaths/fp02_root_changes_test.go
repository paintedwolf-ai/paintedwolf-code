package projectpaths_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// FP02 acceptance: moving a root updates $api to the new path, a stale
// absolute path in command source refuses with ROOT_NOT_ATTACHED and
// address_in_command=true (naming $api), while a stale @label in a tool field
// refuses with ROOT_NOT_ATTACHED and address_in_command=false (naming @api).
func TestFP02MoveRootStaleAbsCommandVsFieldReject(t *testing.T) {
	ctx := t.Context()
	oldDir := t.TempDir()
	newDir := t.TempDir()
	webDir := t.TempDir()
	scratchDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(newDir, "config.json"), []byte(`{"ok":true}`), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	const projectID = "proj-fp02-move"
	apiBefore := projectroot.RootRef{ID: "r-api", Label: "api", Variable: "api", Path: oldDir, IsPrimary: true}
	webBefore := projectroot.RootRef{ID: "r-web", Label: "web", Variable: "web", Path: webDir}
	apiAfter := apiBefore
	apiAfter.Path = newDir

	var history projectroot.History
	// Move api and detach web.
	history.Record(projectID, []projectroot.RootRef{apiBefore, webBefore}, []projectroot.RootRef{apiAfter})

	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: projectID, SessionID: "sess-1"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{apiAfter},
			ActiveRootID: apiAfter.ID,
			RootHistory:  history.View(projectID),
		},
		Host: tools.InvocationHost{
			SessionScratchDir: scratchDir,
		},
	}

	// $api now resolves to newDir.
	vars := projectpaths.FolderVariables(tc)
	if vars["api"] != filepath.Clean(newDir) {
		t.Fatalf("FolderVariables[api] = %q want %q", vars["api"], filepath.Clean(newDir))
	}

	// Command operand using stale absolute path refuses with address_in_command=true.
	paths, err := projectpaths.NewProgramPaths(ctx, nil, tc, "")
	if err != nil {
		t.Fatalf("NewProgramPaths: %v", err)
	}
	_, err = paths.Bind(ctx, filepath.Join(oldDir, "config.json"), false)
	var cmdReject *toolrejection.ToolReject
	if !errors.As(err, &cmdReject) || cmdReject.Code != policycode.RootNotAttached {
		t.Fatalf("command stale abs err = %v; want %s", err, policycode.RootNotAttached)
	}
	if inCmd, _ := cmdReject.Data["address_in_command"].(bool); !inCmd {
		t.Fatalf("command stale abs address_in_command = %v; want true", cmdReject.Data["address_in_command"])
	}
	cmdVars, _ := cmdReject.Data["attached_folder_variables"].([]string)
	if !slices.Contains(cmdVars, "$api (session folder)") || !slices.Contains(cmdVars, "$scratch") {
		t.Fatalf("command attached_folder_variables = %v", cmdVars)
	}

	// A stale @web or $web in a path field refuses with address_in_command=false.
	for _, field := range []string{"@web/config.json", "$web/config.json"} {
		_, err = projectpaths.ResolveRead(ctx, nil, tc, field)
		var fieldReject *toolrejection.ToolReject
		if !errors.As(err, &fieldReject) || fieldReject.Code != policycode.RootNotAttached {
			t.Fatalf("field stale %s err = %v; want %s", field, err, policycode.RootNotAttached)
		}
		if inCmd, _ := fieldReject.Data["address_in_command"].(bool); inCmd {
			t.Fatalf("field stale %s address_in_command = true; want false", field)
		}
		fieldFolders, _ := fieldReject.Data["attached_folders"].([]string)
		if !slices.Contains(fieldFolders, "@api (session folder)") {
			t.Fatalf("field attached_folders = %v", fieldFolders)
		}
	}
}
