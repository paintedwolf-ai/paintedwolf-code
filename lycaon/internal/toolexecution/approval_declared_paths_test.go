package toolexecution

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func approvalCatalog(t *testing.T) *toolschema.Config {
	t.Helper()
	cfg, err := toolschema.LoadBundled()
	testutil.FailErr(t, "load approval schemas", err)
	return cfg
}

func TestApprovalSubjectIdentityAcrossSchemaChanges(t *testing.T) {
	cfg := approvalCatalog(t)
	registry, err := tools.NewCatalogRegistry(cfg)
	testutil.FailErr(t, "registry", err)
	testutil.FailErr(t, "register operation", registry.RegisterOperation("read"))
	const remote = "remote_search"
	const extension = "extension_search"
	for name, source := range map[string]string{remote: tools.ToolSourceMCP, extension: ""} {
		testutil.FailErr(t, "register "+name, registry.RegisterDefinition(tools.Definition{
			Meta:     tools.ToolMeta{Name: name, Description: "search", ArgsSchema: map[string]any{"type": "object"}, Source: source},
			Contract: toolcontract.External("test"),
			Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
		}))
	}
	metadata := &Metadata{registry: registry}
	b := Boundary{Metadata: metadata}
	root := t.TempDir()
	tc := tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Label: "root", Path: root, IsPrimary: true}}, ActiveRootID: "root"},
		Identity: tools.InvocationIdentity{SessionID: "session"},
	}
	entry, err := toolschema.ParseEntry(extension, []byte(`description: Search
path_arguments: ["items.[].source"]
schema:
  type: object
  properties:
    items:
      type: array
      items:
        type: object
        properties:
          source: {type: string}
          destination: {type: string}
`))
	testutil.FailErr(t, "parse extension", err)
	session := toolschema.ConfigFromEntries(map[string]toolschema.Entry{extension: entry, remote: entry})
	metadata.SetToolSchemaSource(func(_ context.Context, id string) *toolschema.Config {
		if id != tc.Identity.SessionID {
			t.Fatalf("wrong session %q", id)
		}
		return session
	})
	for _, test := range []struct {
		name string
		want []string
	}{
		{extension, []string{"first", "second"}},
		{remote, nil},
		{"unknown", nil},
		{"read", []string{"native"}},
	} {
		args := map[string]any{"query": "query", "items": []any{map[string]any{"source": "first", "extra": "hidden"}, map[string]any{"source": "second"}}, "path": "native"}
		if test.name != "read" {
			(toolcontract.CommandPaths{Writes: []string{"injected"}}).Put(args)
		}
		if _, reject := metadata.bindInvocationSchema(t.Context(), test.name, &tc); reject != nil {
			t.Fatal(reject)
		}
		prev := session
		session = toolschema.ConfigFromEntries(map[string]toolschema.Entry{})
		action := proposedActionFromPolicy(b.preInvokePolicyContext(test.name, "", args, tc, confine.Request{}))
		direct, _ := DirectIPReview(test.name, args, tc, nil, nil)
		socket := socketCapabilityProposedAction(test.name, args, tc, tc.ChatSessionID(), nil, confine.Request{})
		var resolved []string
		for _, file := range test.want {
			resolved = append(resolved, fspath.CanonicalPath(filepath.Join(root, file)))
		}
		for _, review := range []hitl.ProposedAction{action, direct, socket} {
			inv := review.Invocation
			if !slices.Equal(inv.Files, test.want) || !slices.Equal(inv.ResolvedFiles, resolved) || inv.NativePathTargets != nil {
				t.Fatalf("%s files %q resolved %q targets %+v", test.name, inv.Files, inv.ResolvedFiles, inv.NativePathTargets)
			}
		}
		if _, reject := metadata.bindInvocationSchema(t.Context(), test.name, &tc); reject != nil {
			t.Fatal(reject)
		}
		if test.name == extension && len(ResolvedApprovalFiles(test.name, args, tc)) != 0 {
			t.Fatal("new invocation inherited withdrawn paths")
		}
		session = prev
	}

	policy := &capturePolicy{}
	executor := NewExecutor(policy, registry, "implement")
	executor.Metadata.SetToolSchemas(session)
	moved := entry
	moved.PathArguments = []string{"items.[].destination"}
	replacement := toolschema.ConfigFromEntries(map[string]toolschema.Entry{extension: moved})
	executor.Metadata.SetToolSchemaSource(func(context.Context, string) *toolschema.Config {
		active := session
		session = replacement
		return active
	})
	args := map[string]any{"items": []any{map[string]any{"source": "bound", "destination": "moved"}}}
	for _, want := range []string{"bound", "moved"} {
		*policy = capturePolicy{}
		_, err = executor.Invoke(t.Context(), extension, args, tc)
		testutil.FailErr(t, "invoke extension", err)
		inv := proposedActionFromPolicy(policy.eval).Invocation
		if inv.Tool != extension || !slices.Equal(inv.Files, []string{want}) || !slices.Equal(inv.ResolvedFiles, []string{fspath.CanonicalPath(filepath.Join(root, want))}) {
			t.Fatalf("reviewed %q (%q), want %q", inv.Files, inv.ResolvedFiles, want)
		}
	}
	moved.PathArguments = []string{}
	for _, unavailable := range []*toolschema.Config{nil, toolschema.ConfigFromEntries(nil), toolschema.ConfigFromEntries(map[string]toolschema.Entry{extension: moved})} {
		session = unavailable
		*policy = capturePolicy{}
		if _, err := executor.Invoke(t.Context(), extension, args, tc); err == nil || policy.eval.ToolName != "" {
			t.Fatal("missing file review reached evaluation")
		}
	}
}

// Every catalog command a program binds natively reviews the path targets its
// owner projected, and only the bound operation's own call consumes them.
func TestBoundCatalogCommandsReviewTheirOwnerPathTargets(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "language catalog", err)
	parent, tc := frameFixture(t)
	child := parent
	child.Identity = toolcontract.ExecutionIdentity{ProgramID: "program", NodeID: "stage", ExecutionID: "child", ParentExecutionID: "parent"}
	b := Boundary{Metadata: &Metadata{}}
	want := []hitl.NativePathTarget{{Path: "/outside/input"}, {Path: "/outside/output", Write: true}}
	bound := 0
	for _, spec := range catalog.Commands {
		if toolcontract.IsClass(spec.Name, toolcontract.ClassCommandSurface) || toolcontract.IsCommandOperation(spec.Name) {
			continue
		}
		definition, err := toolcontract.CatalogCommandOperation(spec, nil)
		testutil.FailErr(t, "catalog operation "+spec.Name, err)
		var operation toolcontract.BoundOperation
		ok := false
		for _, effect := range spec.Effects {
			if operation, err = toolcontract.BindOperation(definition, child, spec.Name, effect.Mode, nil); err == nil {
				ok = true
				break
			}
		}
		if !ok {
			continue
		}
		bound++
		args := commandprogram.ArgvReview{PathTargets: []commandprogram.PathTarget{{Path: "/outside/input"}, {Path: "/outside/output", Write: true}}}.Arguments()
		for _, call := range []struct {
			tool   string
			native *toolcontract.BoundOperation
			want   []hitl.NativePathTarget
		}{
			{spec.Name, &operation, want},
			{spec.Name, nil, nil},
			{"extension_search", &operation, nil},
		} {
			invocation := tc
			invocation.Invocation.NativeOperation = call.native
			action := proposedActionFromPolicy(b.preInvokePolicyContext(call.tool, "", args, invocation, confine.Request{}))
			if !slices.Equal(action.Invocation.NativePathTargets, call.want) {
				t.Fatalf("%s bound=%t: targets %+v, want %+v", call.tool, call.native != nil, action.Invocation.NativePathTargets, call.want)
			}
			if call.want != nil && !slices.Equal(action.Invocation.Files, []string{"/outside/input", "/outside/output"}) {
				t.Fatalf("%s: reviewed files %q", call.tool, action.Invocation.Files)
			}
		}
	}
	if bound == 0 {
		t.Fatal("no catalog command bound natively")
	}
}
