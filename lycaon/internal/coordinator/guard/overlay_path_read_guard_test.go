package guard_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

const testSandboxReadPath = "/Users/me/.config/paintedwolf/worker-branches/deadbeef/job-a/shellsim/builtins.py"

func TestObserveCoordinatorWorkerBranchPathBlocksSandboxPath(t *testing.T) {
	sess := &api.Session{ID: "parent-1", AgentType: "coordinator"}
	gc := oar.NewGuardContext()
	guard.ObserveCoordinatorWorkerBranchPath(
		sess,
		"read",
		map[string]any{"path": testSandboxReadPath},
		gc)

	if !observeHasCode(t, gc, policycode.CoordinatorOverlayPathReadForbidden.String()) {
		t.Fatalf("want %s in %v", policycode.CoordinatorOverlayPathReadForbidden, gc.Invocation.ArgValidationErrors)
	}
	if gc.RejectData[policycode.CoordinatorOverlayPathReadForbidden.String()]["path"] != "shellsim/builtins.py" {
		t.Fatalf("reject path = %#v want repo-relative", gc.RejectData[policycode.CoordinatorOverlayPathReadForbidden.String()])
	}
	if !gc.Workers.PathIsWorkerBranch {
		t.Fatal("path_is_worker_branch fact is unset")
	}
}

func TestObserveCoordinatorWorkerBranchPathBlocksCommandCwd(t *testing.T) {
	sess := &api.Session{ID: "parent-1", AgentType: "coordinator"}
	gc := oar.NewGuardContext()
	guard.ObserveCoordinatorWorkerBranchPath(
		sess,
		"command",
		map[string]any{"cwd": "/Users/me/.config/paintedwolf/worker-branches/deadbeef/job-a"},
		gc)
	if !observeHasCode(t, gc, policycode.CoordinatorOverlayPathReadForbidden.String()) {
		t.Fatalf("want %s for command cwd", policycode.CoordinatorOverlayPathReadForbidden)
	}
	if gc.RejectData[policycode.CoordinatorOverlayPathReadForbidden.String()]["path"] != "." {
		t.Fatalf("reject path = %#v want '.'", gc.RejectData[policycode.CoordinatorOverlayPathReadForbidden.String()])
	}
}

func TestObserveCoordinatorWorkerBranchPathBlocksReplaceLines(t *testing.T) {
	sess := &api.Session{ID: "parent-1", AgentType: "coordinator"}
	gc := oar.NewGuardContext()
	guard.ObserveCoordinatorWorkerBranchPath(
		sess,
		"replace_lines",
		map[string]any{"path": testSandboxReadPath},
		gc)
	if !observeHasCode(t, gc, policycode.CoordinatorOverlayPathReadForbidden.String()) {
		t.Fatalf("want %s for replace_lines", policycode.CoordinatorOverlayPathReadForbidden)
	}
}

func TestObserveCoordinatorWorkerBranchPathAllowsPrimaryPath(t *testing.T) {
	sess := &api.Session{ID: "parent-1", AgentType: "coordinator"}
	gc := oar.NewGuardContext()
	guard.ObserveCoordinatorWorkerBranchPath(
		sess,
		"read",
		map[string]any{"path": "shellsim/builtins.py"},
		gc)

	if observeHasCode(t, gc, policycode.CoordinatorOverlayPathReadForbidden.String()) {
		t.Fatal("primary read should pass")
	}
}

func TestObserveCoordinatorWorkerBranchPathSkipsWorkerChild(t *testing.T) {
	sess := &api.Session{ID: "child-1", ParentSessionID: "parent-1", AgentType: "implementer"}
	gc := oar.NewGuardContext()
	guard.ObserveCoordinatorWorkerBranchPath(
		sess,
		"read",
		map[string]any{"path": testSandboxReadPath},
		gc)

	if observeHasCode(t, gc, policycode.CoordinatorOverlayPathReadForbidden.String()) {
		t.Fatal("worker child should pass")
	}
}

func TestObserveCoordinatorWorkerBranchPathChecksEveryCandidate(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"cwd after primary path": {"path": "README.md", "cwd": testSandboxReadPath},
		"string paths":           {"paths": []string{"README.md", testSandboxReadPath}},
		"decoded paths":          {"paths": []any{"README.md", 17, testSandboxReadPath}},
	} {
		t.Run(name, func(t *testing.T) {
			gc := oar.NewGuardContext()
			guard.ObserveCoordinatorWorkerBranchPath(&api.Session{ID: "parent", AgentType: "coordinator"}, "read", args, gc)
			if !gc.Workers.PathIsWorkerBranch || gc.RejectData[policycode.CoordinatorOverlayPathReadForbidden.String()]["path"] != "shellsim/builtins.py" {
				t.Fatalf("worker path hidden by earlier primary path: %+v", gc.RejectData)
			}
		})
	}
}

// A worker-branch path is found in every argument every bundled tool schema
// declares, at its declared nesting, not only in path-named arguments.
func TestObserveCoordinatorWorkerBranchPathChecksEveryDeclaredArgument(t *testing.T) {
	schemas, err := toolschema.LoadSchemaDirWithOperations(filepath.Join(testutil.CheckoutRoot(t), "lycaon/config/packs/painted-wolf/platform/tools/schemas"))
	testutil.FailErr(t, "load tool schemas", err)
	for tool := range schemas.Tools {
		meta, ok := schemas.ToolMeta(tool)
		if !ok {
			continue
		}
		for _, field := range toolschema.ArgFieldPaths(meta.ArgsSchema) {
			args := map[string]any{}
			node := args
			parts := strings.Split(field, ".")
			for _, part := range parts[:len(parts)-1] {
				child := map[string]any{}
				node[part] = []any{child}
				node = child
			}
			node[parts[len(parts)-1]] = testSandboxReadPath
			gc := oar.NewGuardContext()
			guard.ObserveCoordinatorWorkerBranchPath(&api.Session{ID: "parent", AgentType: "coordinator"}, tool, args, gc)
			if !gc.Workers.PathIsWorkerBranch {
				t.Errorf("%s argument %s: worker-branch path not observed", tool, field)
			}
		}
	}
}
