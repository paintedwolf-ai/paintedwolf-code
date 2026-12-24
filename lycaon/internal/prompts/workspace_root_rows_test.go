package prompts_test

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWorkspaceRootRowsMarkActiveRootByID(t *testing.T) {
	primary := projectroot.RootRef{ID: "r1", Label: "app", Path: "/abs/app", IsPrimary: true}
	draft := projectroot.RootRef{ID: "r2", Label: "Draft", Path: "/abs/draft"}

	cases := []struct {
		name        string
		roots       []projectroot.RootRef
		activeID    string
		wantActive  string
		wantPrimary string
	}{
		{name: "single root marks itself active", roots: []projectroot.RootRef{primary}, activeID: "", wantActive: "r1", wantPrimary: "r1"},
		{name: "empty active id falls back to primary", roots: []projectroot.RootRef{primary, draft}, activeID: "", wantActive: "r1", wantPrimary: "r1"},
		{name: "active id marks the active row", roots: []projectroot.RootRef{primary, draft}, activeID: "r2", wantActive: "r2", wantPrimary: "r1"},
		{name: "active id equal to primary", roots: []projectroot.RootRef{primary, draft}, activeID: "r1", wantActive: "r1", wantPrimary: "r1"},
		{name: "unknown active id falls back to primary", roots: []projectroot.RootRef{primary, draft}, activeID: "nope", wantActive: "r1", wantPrimary: "r1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, omitted := prompts.WorkspaceRootRows(tc.roots, tc.activeID)
			if omitted != 0 || len(rows) != len(tc.roots) {
				t.Fatalf("rows=%v omitted=%d", rows, omitted)
			}
			for i, row := range rows {
				id := tc.roots[i].ID
				if row["is_active"] != (id == tc.wantActive) {
					t.Fatalf("row %q is_active=%v want %v", id, row["is_active"], id == tc.wantActive)
				}
				if row["is_primary"] != (id == tc.wantPrimary) {
					t.Fatalf("row %q is_primary=%v", id, row["is_primary"])
				}
			}
		})
	}
}

func TestWorkspaceRootRowsKeepWorkerBranchSessionFolderActive(t *testing.T) {
	// A worker session's WorkspacePath is a branch directory, not a root path:
	// matching by path would leave every row inactive.
	primary := projectroot.RootRef{ID: "r1", Label: "app", Path: "/abs/app", IsPrimary: true}
	draft := projectroot.RootRef{ID: "r2", Label: "Draft", Path: "/abs/draft"}
	rows, omitted := prompts.WorkspaceRootRows([]projectroot.RootRef{primary, draft}, "r2")
	if omitted != 0 {
		t.Fatalf("omitted=%d", omitted)
	}
	if rows[1]["is_active"] != true || rows[0]["is_active"] != false {
		t.Fatalf("active row mismatch: %+v", rows)
	}
}

func TestWorkspaceRootRowsCapsAtCollectionLimit(t *testing.T) {
	roots := make([]projectroot.RootRef, pongoplain.MaxCollectionItems+2)
	for i := range roots {
		roots[i] = projectroot.RootRef{ID: fmt.Sprintf("r%03d", i), Label: fmt.Sprintf("root-%03d", i), Path: fmt.Sprintf("/abs/root-%03d", i)}
	}
	roots[0].IsPrimary = true

	rows, omitted := prompts.WorkspaceRootRows(roots, "r001")
	if len(rows) != pongoplain.MaxCollectionItems {
		t.Fatalf("rows=%d want %d", len(rows), pongoplain.MaxCollectionItems)
	}
	if omitted != 2 {
		t.Fatalf("omitted=%d want 2", omitted)
	}
	if rows[0]["label"] != "root-000" || rows[1]["is_active"] != true {
		t.Fatalf("capped rows lost order or active mark: %+v %+v", rows[0], rows[1])
	}
}

func TestWorkspaceRootRowsReservesSlotForActiveRootBeyondCap(t *testing.T) {
	roots := make([]projectroot.RootRef, pongoplain.MaxCollectionItems+3)
	for i := range roots {
		roots[i] = projectroot.RootRef{
			ID:       fmt.Sprintf("r%03d", i),
			Label:    fmt.Sprintf("root-%03d", i),
			Variable: fmt.Sprintf("root_%03d", i),
			Path:     fmt.Sprintf("/abs/root-%03d", i),
		}
	}
	roots[0].IsPrimary = true
	activeIdx := pongoplain.MaxCollectionItems + 1

	rows, omitted := prompts.WorkspaceRootRows(roots, roots[activeIdx].ID)
	if len(rows) != pongoplain.MaxCollectionItems {
		t.Fatalf("rows=%d want %d", len(rows), pongoplain.MaxCollectionItems)
	}
	if omitted != 3 {
		t.Fatalf("omitted=%d want 3", omitted)
	}
	for i := range pongoplain.MaxCollectionItems - 1 {
		if rows[i]["label"] != roots[i].Label || rows[i]["is_active"] != false {
			t.Fatalf("row %d = %+v want %s inactive", i, rows[i], roots[i].Label)
		}
	}
	last := rows[len(rows)-1]
	if last["label"] != roots[activeIdx].Label || last["is_active"] != true {
		t.Fatalf("last row = %+v want %s active", last, roots[activeIdx].Label)
	}
	if got := prompts.SiblingRootVariable(rows); got != "root_000" {
		t.Fatalf("SiblingRootVariable = %q want root_000", got)
	}
}

func TestSiblingRootVariableSelection(t *testing.T) {
	primary := projectroot.RootRef{ID: "r1", Label: "app", Variable: "app", Path: "/abs/app", IsPrimary: true}
	secondary := projectroot.RootRef{ID: "r2", Label: "web", Variable: "web", Path: "/abs/web"}

	if got := prompts.SiblingRootVariable(nil); got != "" {
		t.Fatalf("empty sibling = %q", got)
	}
	oneRows, _ := prompts.WorkspaceRootRows([]projectroot.RootRef{primary}, "r1")
	if got := prompts.SiblingRootVariable(oneRows); got != "" {
		t.Fatalf("single root sibling = %q", got)
	}
	firstActive, _ := prompts.WorkspaceRootRows([]projectroot.RootRef{primary, secondary}, "r1")
	if got := prompts.SiblingRootVariable(firstActive); got != "web" {
		t.Fatalf("first active sibling = %q want web", got)
	}
	secondActive, _ := prompts.WorkspaceRootRows([]projectroot.RootRef{primary, secondary}, "r2")
	if got := prompts.SiblingRootVariable(secondActive); got != "app" {
		t.Fatalf("second active sibling = %q want app", got)
	}
}

func TestWorkspaceRootRowsEmptyRoots(t *testing.T) {
	rows, omitted := prompts.WorkspaceRootRows(nil, "")
	if rows == nil || len(rows) != 0 || omitted != 0 {
		t.Fatalf("rows=%v omitted=%d", rows, omitted)
	}
}

func TestMergeWorkspaceRootsVarsDelegatesToBuilder(t *testing.T) {
	primary := projectroot.RootRef{ID: "r1", Label: "app", Path: "/abs/app", IsPrimary: true}
	draft := projectroot.RootRef{ID: "r2", Label: "Draft", Path: "/abs/draft"}

	vars := map[string]any{}
	prompts.MergeWorkspaceRootsVars(vars, []projectroot.RootRef{primary, draft}, "r2")
	if vars["project_dir"] != "/abs/draft" {
		t.Fatalf("project_dir=%v want active root path", vars["project_dir"])
	}
	if vars["workspace_roots_omitted_count"] != 0 {
		t.Fatalf("omitted=%v", vars["workspace_roots_omitted_count"])
	}
	rows, _ := vars["workspace_roots"].([]map[string]any)
	if len(rows) != 2 || rows[1]["is_active"] != true || rows[0]["is_active"] != false {
		t.Fatalf("rows=%+v", rows)
	}

	empty := map[string]any{}
	prompts.MergeWorkspaceRootsVars(empty, nil, "")
	if empty["workspace_roots_omitted_count"] != 0 {
		t.Fatalf("empty vars=%+v", empty)
	}
	if _, ok := empty["project_dir"]; ok {
		t.Fatalf("empty roots must not set project_dir: %+v", empty)
	}
}

// The cross-root example names the first listed folder that is neither the
// session folder nor readable only with exact approval.
func TestSiblingRootVariableSkipsSessionAndApprovalFolders(t *testing.T) {
	restricted, err := configdir.Root()
	testutil.FailErr(t, "configdir.Root", err)
	app := projectroot.RootRef{ID: "a", Label: "app", Variable: "app", Path: "/abs/app", IsPrimary: true}
	web := projectroot.RootRef{ID: "w", Label: "web", Variable: "web", Path: "/abs/web"}
	keys := projectroot.RootRef{ID: "k", Label: "keys", Variable: "keys", Path: restricted}
	for _, c := range []struct {
		name   string
		roots  []projectroot.RootRef
		active string
		want   string
	}{
		{"single root", []projectroot.RootRef{app}, "a", ""},
		{"sibling after session folder", []projectroot.RootRef{app, web}, "a", "web"},
		{"session folder listed second", []projectroot.RootRef{app, web}, "w", "app"},
		{"approval sibling skipped", []projectroot.RootRef{app, keys, web}, "a", "web"},
		{"only approval siblings", []projectroot.RootRef{app, keys}, "a", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			vars := map[string]any{}
			prompts.MergeWorkspaceRootsVars(vars, c.roots, c.active)
			if got := vars["sibling_root_variable"]; got != c.want {
				t.Fatalf("sibling_root_variable = %q, want %q", got, c.want)
			}
		})
	}
}
