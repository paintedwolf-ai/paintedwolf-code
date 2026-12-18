package toolexecution

import (
	"context"
	"fmt"
	"os"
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
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestApprovalResolutionPreservesUnresolvedTargets(t *testing.T) {
	root := t.TempDir()
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Label: "folder", Path: root, IsPrimary: true}},
			ActiveRootID: "root"},
	}
	tc.Invocation.PathArguments = approvalCatalog(t).Tools["copy"].PathArguments
	for _, worker := range []bool{false, true} {
		if worker {
			tc.Source.WorkerBranchRoot = t.TempDir()
		}
		for _, invalid := range []string{"../escape.txt", "@missing/file.txt", "nul\x00path"} {
			args := map[string]any{"copies": []any{map[string]any{"from": "valid.txt", "to": invalid}}}
			got := ResolvedApprovalFiles("copy", args, tc)
			if len(got) != 2 || !filepath.IsAbs(got[0]) || got[1] != "" {
				t.Fatalf("worker=%t invalid=%q: partial resolution %v", worker, invalid, got)
			}
		}
	}
}

func TestApprovalPathPreservesLiteralDollarFilenameOutsideCwdAndPythonScript(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dashDir := filepath.Join(base, "dash")
	apiDir := filepath.Join(base, "api")
	literalDir := filepath.Join(dashDir, "$api")
	literalFile := filepath.Join(literalDir, "notes.txt")
	testutil.FailErr(t, "mkdir literal $api", os.MkdirAll(literalDir, 0o755))
	testutil.FailErr(t, "mkdir api", os.MkdirAll(apiDir, 0o755))
	testutil.FailErr(t, "write literal file", os.WriteFile(literalFile, []byte("literal\n"), 0o644))

	var tc tools.ToolContext
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-dash", Label: "dash", Variable: "dash", Path: dashDir, IsPrimary: true},
		{ID: "r-api", Label: "api", Variable: "api", Path: apiDir},
	}
	tc.Source.ActiveRootID = "r-dash"

	// Generic structured path fields and socket paths keep literal "$api/notes.txt"
	// faithful to actual execution under the active root.
	approvalAbs, err := tools.ApprovalFilePath(tc, "$api/notes.txt")
	testutil.FailErr(t, "ApprovalFilePath literal $api/notes.txt", err)
	execResolved, err := projectpaths.ResolveRead(t.Context(), nil, tc, "$api/notes.txt")
	testutil.FailErr(t, "ResolveRead literal $api/notes.txt", err)
	if approvalAbs != execResolved.Abs || approvalAbs != literalFile {
		t.Fatalf("literal $api/notes.txt mismatch: approval=%q exec=%q want=%q", approvalAbs, execResolved.Abs, literalFile)
	}
	tc.Invocation.PathArguments = approvalCatalog(t).Tools["read"].PathArguments
	reviewed := ResolvedApprovalFiles("read", map[string]any{"path": "$api/notes.txt"}, tc)
	wantCanon := fspath.CanonicalPath(literalFile)
	if len(reviewed) != 1 || reviewed[0] != wantCanon {
		t.Fatalf("ResolvedApprovalFiles literal $api/notes.txt = %v, want [%q]", reviewed, wantCanon)
	}
	if sock := tools.SocketArgPath(tc, "$api/notes.txt"); sock != literalFile {
		t.Fatalf("SocketArgPath literal $api/notes.txt = %q, want %q", sock, literalFile)
	}

	// Only cwd and python script expand leading $name via ApprovalFolderVariablePath.
	scriptAbs, err := tools.ApprovalFolderVariablePath(tc, "$api/tools/check.py")
	testutil.FailErr(t, "ApprovalFolderVariablePath python script", err)
	if want := filepath.Join(apiDir, "tools", "check.py"); scriptAbs != want {
		t.Fatalf("ApprovalFolderVariablePath($api/tools/check.py) = %q, want %q", scriptAbs, want)
	}
}

// A captured command can interleave access directions. Approval groups
// reads first and file screening needs an unambiguous write destination.
func TestCommandReviewConservesBoundPathsAcrossApprovalAndScreening(t *testing.T) {
	t.Parallel()
	for mask := 0; mask < 16; mask++ {
		var review commandprogram.ArgvReview
		var reads, writes []hitl.NativePathTarget
		for i := 0; i < 4; i++ {
			path := fmt.Sprintf("folder/%d", i)
			write := mask&(1<<i) != 0
			review.PathTargets = append(review.PathTargets, commandprogram.PathTarget{Path: path, Write: write})
			item := hitl.NativePathTarget{Path: path, Write: write}
			if write {
				writes = append(writes, item)
			} else {
				reads = append(reads, item)
			}
		}
		args := review.Arguments()
		want := slices.Concat(reads, writes)
		if got := nativePathTargetsFromArgs("command", args, nil); !slices.Equal(got, want) {
			t.Fatalf("paths %v: got %v want %v", review.PathTargets, got, want)
		}
		destination := ""
		if len(writes) == 1 {
			destination = writes[0].Path
		}
		if got := fileSecretPath(args); got != destination {
			t.Fatalf("paths %v routed to %q, want %q", review.PathTargets, got, destination)
		}
	}
	for _, tc := range []struct {
		args map[string]any
		want []hitl.NativePathTarget
	}{
		{commandprogram.ArgvReview{}.Arguments(), nil},
		{commandprogram.ArgvReview{PathTargets: []commandprogram.PathTarget{}}.Arguments(), []hitl.NativePathTarget{}},
		{map[string]any{"path_targets": "malformed"}, []hitl.NativePathTarget{}},
		{map[string]any{"path_targets": map[string]any{"write": []string{"unsupported"}}}, []hitl.NativePathTarget{}},
		{map[string]any{"path_targets": map[string]any{"read": []any{1, "src"}, "write": []any{"out", nil}}}, []hitl.NativePathTarget{{Path: "src"}, {Path: "out", Write: true}}},
	} {
		got := nativePathTargetsFromArgs("command", tc.args, nil)
		if (got == nil) != (tc.want == nil) || !slices.Equal(got, tc.want) || fileSecretPath(tc.args) != "" {
			t.Fatalf("unsupported or absent inputs %#v: got %#v, destination %q", tc.args, got, fileSecretPath(tc.args))
		}
	}
}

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
