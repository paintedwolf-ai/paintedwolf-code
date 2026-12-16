package toolexecution

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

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
		metadata.bindPathArguments(t.Context(), test.name, &tc)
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
		metadata.bindPathArguments(t.Context(), test.name, &tc)
		if test.name == extension && len(ResolvedApprovalFiles(test.name, args, tc)) != 0 {
			t.Fatal("new invocation inherited withdrawn paths")
		}
		session = prev
	}
}
