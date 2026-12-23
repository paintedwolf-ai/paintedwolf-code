package toolexecution

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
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

// Every tool the catalog lets save a result writes that file, whether or not
// the call carries an owner-bound path projection.
func TestSaveAsDestinationIsAWriteTargetForEveryProducer(t *testing.T) {
	t.Parallel()
	const dest = "@scratch/out/result.json"
	want := hitl.NativePathTarget{Path: dest, Write: true}
	producers := 0
	for name, entry := range approvalCatalog(t).Tools {
		if !entry.SaveAs {
			continue
		}
		producers++
		for _, args := range []map[string]any{
			{"save_as": "out/result.json"},
			{"save_as": dest, "path_targets": map[string]any{"read": []any{"src"}}},
			{"save_as": dest, "stdin_from": "input.txt"},
		} {
			targets := nativePathTargetsFromArgs(name, args, nil)
			files := filesFromArgs(name, args, entry.PathArguments, nil)
			if !slices.Contains(targets, want) {
				t.Errorf("%s %v: targets = %+v, want %+v", name, args, targets, want)
			}
			if len(files) < len(targets) {
				t.Fatalf("%s %v: files %v omit targets %+v", name, args, files, targets)
			}
			for i, target := range targets {
				if files[i] != target.Path {
					t.Errorf("%s %v: files %v do not line up with targets %+v", name, args, files, targets)
				}
			}
		}
	}
	if producers == 0 {
		t.Fatal("the catalog declares no save_as producer")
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

type captureApprovalExplainer struct {
	seen []hitl.ProposedAction
}

func (c *captureApprovalExplainer) ExplainApproval(action hitl.ProposedAction) toolapproval.ApprovalExplanation {
	c.seen = append(c.seen, action)
	return toolapproval.ApprovalExplanation{}
}

func TestPythonAwaitApprovalBindsScriptCWDAndModulePresentation(t *testing.T) {
	t.Parallel()
	rootDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval temp root", err)
	subDir := filepath.Join(rootDir, "pkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(subDir, 0o755))
	scriptPath := filepath.Join(subDir, "run.py")
	testutil.FailErr(t, "write script", os.WriteFile(scriptPath, []byte("print('ok')\n"), 0o600))

	newTC := func() tools.ToolContext {
		return tools.ToolContext{
			Source: tools.InvocationSource{
				Roots: []projectroot.RootRef{{
					ID:        "root-1",
					Label:     "main",
					Path:      rootDir,
					IsPrimary: true,
				}},
				ActiveRootID: "root-1",
			},
		}
	}

	t.Run("binds cwd and script and presents real script path", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
		capture := &captureApprovalExplainer{}
		exec.Approvals.SetApprovalExplainer(capture)

		tc := newTC()
		_, err := exec.Approvals.awaitApproval(
			t.Context(),
			"python",
			map[string]any{"cwd": "pkg", "script": "run.py"},
			&tc,
			nil,
			confine.Request{},
		)
		if err == nil {
			t.Fatal("expected checkpoint-not-configured error after explainer capture")
		}
		if len(capture.seen) != 1 {
			t.Fatalf("explainer calls = %d, want 1", len(capture.seen))
		}
		wantScript := filepath.ToSlash(scriptPath)
		wantCWD := filepath.ToSlash(subDir)
		if capture.seen[0].Presentation.Command != wantScript {
			t.Fatalf("Presentation.Command = %q, want %q", capture.seen[0].Presentation.Command, wantScript)
		}
		bound, ok := tc.Host.BoundPython.(*projectpaths.PythonBoundInvocation)
		if !ok || bound == nil || !bound.HasCWD || !bound.HasScript {
			t.Fatalf("BoundPython = %#v, want *projectpaths.PythonBoundInvocation with HasCWD and HasScript", tc.Host.BoundPython)
		}
		if bound.CWD.GuestPath != wantCWD {
			t.Fatalf("BoundPython.CWD.GuestPath = %q, want %q", bound.CWD.GuestPath, wantCWD)
		}
		if bound.Script.GuestPath != wantScript {
			t.Fatalf("BoundPython.Script.GuestPath = %q, want %q", bound.Script.GuestPath, wantScript)
		}
	})

	t.Run("presents module invocation when no script is provided", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
		capture := &captureApprovalExplainer{}
		exec.Approvals.SetApprovalExplainer(capture)

		tc := newTC()
		_, err := exec.Approvals.awaitApproval(
			t.Context(),
			"python",
			map[string]any{"module": "portablepython.help"},
			&tc,
			nil,
			confine.Request{},
		)
		if err == nil {
			t.Fatal("expected checkpoint-not-configured error after explainer capture")
		}
		if len(capture.seen) != 1 {
			t.Fatalf("explainer calls = %d, want 1", len(capture.seen))
		}
		if capture.seen[0].Presentation.Command != "-m portablepython.help" {
			t.Fatalf("Presentation.Command = %q, want %q", capture.seen[0].Presentation.Command, "-m portablepython.help")
		}
		bound, ok := tc.Host.BoundPython.(*projectpaths.PythonBoundInvocation)
		if !ok || bound == nil || bound.HasCWD || bound.HasScript {
			t.Fatalf("BoundPython = %#v, want non-nil *projectpaths.PythonBoundInvocation without CWD/Script for help module", tc.Host.BoundPython)
		}
	})
}

func TestPythonAwaitApprovalRejectsInvalidCWDAndScript(t *testing.T) {
	t.Parallel()
	rootDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval temp root", err)
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(rootDir, "pkg"), 0o755))

	newTC := func() tools.ToolContext {
		return tools.ToolContext{
			Source: tools.InvocationSource{
				Roots: []projectroot.RootRef{{
					ID:        "root-1",
					Label:     "main",
					Path:      rootDir,
					IsPrimary: true,
				}},
				ActiveRootID: "root-1",
			},
		}
	}

	t.Run("rejects outside cwd before reaching approval", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
		capture := &captureApprovalExplainer{}
		exec.Approvals.SetApprovalExplainer(capture)

		outsideDir := t.TempDir()
		tc := newTC()
		_, err := exec.Approvals.awaitApproval(
			t.Context(),
			"python",
			map[string]any{"cwd": outsideDir, "module": "pytest"},
			&tc,
			nil,
			confine.Request{},
		)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != policycode.CwdOutOfScope {
			t.Fatalf("outside cwd err = %v, want *toolrejection.ToolReject with Code=CWD_OUT_OF_SCOPE", err)
		}
		if len(capture.seen) != 0 {
			t.Fatalf("explainer called %d times on invalid cwd, want 0", len(capture.seen))
		}
		if tc.Host.BoundPython != nil {
			t.Fatalf("BoundPython = %+v, want nil on cwd binding error", tc.Host.BoundPython)
		}
	})

	t.Run("rejects missing script before reaching approval", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
		capture := &captureApprovalExplainer{}
		exec.Approvals.SetApprovalExplainer(capture)

		tc := newTC()
		_, err := exec.Approvals.awaitApproval(
			t.Context(),
			"python",
			map[string]any{"cwd": "pkg", "script": "missing.py"},
			&tc,
			nil,
			confine.Request{},
		)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != policycode.ToolArgsInvalid {
			t.Fatalf("missing script err = %v, want *toolrejection.ToolReject with Code=TOOL_ARGS_INVALID", err)
		}
		reason, _ := rej.Data["reason"].(string)
		if !strings.Contains(reason, "missing.py") {
			t.Fatalf("missing script rejection reason = %q, want mention of missing.py", reason)
		}
		if len(capture.seen) != 0 {
			t.Fatalf("explainer called %d times on missing script, want 0", len(capture.seen))
		}
		if tc.Host.BoundPython != nil {
			t.Fatalf("BoundPython = %+v, want nil on script binding error", tc.Host.BoundPython)
		}
	})

	t.Run("enforces shared variable grammar and literal ./ before approval", func(t *testing.T) {
		t.Parallel()
		subRoot, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "eval temp subRoot", err)
		testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(subRoot, "pkg"), 0o755))
		testutil.FailErr(t, "mkdir literal $app", os.MkdirAll(filepath.Join(subRoot, "$app"), 0o755))
		litScript := filepath.Join(subRoot, "$app", "run.py")
		testutil.FailErr(t, "write literal script", os.WriteFile(litScript, []byte("pass\n"), 0o644))
		pkgScript := filepath.Join(subRoot, "pkg", "run.py")
		testutil.FailErr(t, "write pkg script", os.WriteFile(pkgScript, []byte("pass\n"), 0o644))

		richTC := func() tools.ToolContext {
			return tools.ToolContext{
				Source: tools.InvocationSource{
					Roots: []projectroot.RootRef{
						{ID: "root-1", Label: "App", Variable: "app", Path: subRoot, IsPrimary: true},
						{ID: "reserved", Label: "Dev", Variable: "dev", Path: "/dev/sub"},
					},
					ActiveRootID: "root-1",
				},
			}
		}

		// Invalid shell variable name and unavailable root reject before reaching explainer.
		for _, tcBad := range []struct {
			args     map[string]any
			wantCode string
		}{
			{map[string]any{"cwd": "${bad-name}", "module": "pytest"}, "CWD_OUT_OF_SCOPE"},
			{map[string]any{"cwd": "$1bad", "module": "pytest"}, "CWD_OUT_OF_SCOPE"},
			{map[string]any{"cwd": "${dev}", "module": "pytest"}, "CWD_OUT_OF_SCOPE"},
			{map[string]any{"cwd": "${app}/pkg", "script": "${bad-name}/run.py"}, "TOOL_ARGS_INVALID"},
			{map[string]any{"cwd": "${app}/pkg", "script": "$dev/run.py"}, "TOOL_ARGS_INVALID"},
		} {
			exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
			capture := &captureApprovalExplainer{}
			exec.Approvals.SetApprovalExplainer(capture)
			tc := richTC()
			_, err := exec.Approvals.awaitApproval(t.Context(), "python", tcBad.args, &tc, nil, confine.Request{})
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code.String() != tcBad.wantCode {
				t.Errorf("args=%v err=%v, want %s", tcBad.args, err, tcBad.wantCode)
			}
			if len(capture.seen) != 0 {
				t.Errorf("args=%v reached explainer %d times", tcBad.args, len(capture.seen))
			}
		}

		// Braced variable, literal cwd + ./run.py, and root cwd + literal ./$app/run.py
		// bind and reach approval with exact GuestPath values.
		for _, tcOK := range []struct {
			args       map[string]any
			wantCWD    string
			wantScript string
		}{
			{
				args:       map[string]any{"cwd": "${app}/pkg", "script": "${app}/pkg/run.py"},
				wantCWD:    filepath.ToSlash(filepath.Join(subRoot, "pkg")),
				wantScript: filepath.ToSlash(pkgScript),
			},
			{
				args:       map[string]any{"cwd": "./$app", "script": "./run.py"},
				wantCWD:    filepath.ToSlash(filepath.Join(subRoot, "$app")),
				wantScript: filepath.ToSlash(litScript),
			},
			{
				args:       map[string]any{"cwd": ".", "script": "./$app/run.py"},
				wantCWD:    filepath.ToSlash(subRoot),
				wantScript: filepath.ToSlash(litScript),
			},
		} {
			exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
			capture := &captureApprovalExplainer{}
			exec.Approvals.SetApprovalExplainer(capture)
			tc := richTC()
			_, _ = exec.Approvals.awaitApproval(t.Context(), "python", tcOK.args, &tc, nil, confine.Request{})
			bound, ok := tc.Host.BoundPython.(*projectpaths.PythonBoundInvocation)
			if !ok || bound == nil || !bound.HasCWD || !bound.HasScript || bound.CWD.GuestPath != tcOK.wantCWD || bound.Script.GuestPath != tcOK.wantScript {
				t.Errorf("args=%v BoundPython=%#v, want CWD=%q Script=%q", tcOK.args, tc.Host.BoundPython, tcOK.wantCWD, tcOK.wantScript)
			}
			if len(capture.seen) != 1 || capture.seen[0].Presentation.Command != tcOK.wantScript {
				t.Errorf("args=%v explainer=%+v, want Command=%q", tcOK.args, capture.seen, tcOK.wantScript)
			}
		}
	})
}

// A standalone tool's arguments never name approval targets, whatever a model
// puts in the field its host uses for bound paths.
func TestApprovalNativeTargetOrigin(t *testing.T) {
	boundary := &Boundary{Metadata: &Metadata{}}
	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r", Label: "root", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "r"}, Invocation: tools.Invocation{PathArguments: approvalCatalog(t).Tools["view_image"].PathArguments}}
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "load standard approvals", err)
	defer store.Close()
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	outside := t.TempDir()
	fake := map[string]any{"read": []any{}, "write": []any{}}
	for _, value := range []any{nil, false, map[string]any{}, fake, map[string]any{"read": []any{tc.ActiveRootPath()}}} {
		args := map[string]any{"path": outside, "path_targets": value}
		eval := boundary.preInvokePolicyContext("view_image", "fixture", args, tc, confine.Request{})
		action := proposedActionFromPolicy(eval)
		inv := action.Invocation
		result, err := gate.Evaluate(t.Context(), action)
		testutil.FailErr(t, "review outside read", err)
		if inv.NativePathTargets != nil || !slices.Equal(inv.Files, []string{outside}) || result.Gate() != api.GateOutsideRootsRead {
			t.Fatalf("ordinary path lost for %v targets=%+v files=%v gate=%s", value, inv.NativePathTargets, inv.Files, result.Gate())
		}
	}
	args := map[string]any{"project_dir": "site", "download_dir": "downloads", "path_targets": fake}
	capture := proposedActionFromPolicy(boundary.preInvokePolicyContext("capture_page", "fixture", args, tc, confine.Request{}))
	if got := capture.Invocation.NativePathTargets; !slices.Equal(got, []hitl.NativePathTarget{{Path: "site"}, {Path: "site/index.html"}, {Path: "downloads", Write: true}}) {
		t.Fatalf("page authority changed: %+v", got)
	}
}
