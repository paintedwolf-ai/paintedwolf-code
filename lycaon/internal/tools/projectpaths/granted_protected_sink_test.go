package projectpaths_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// canon mirrors the canonical form resolveGranted uses.
func canon(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return resolved
}

func treeWriteGrants(t *testing.T, root string) []pathgrant.Path {
	t.Helper()
	return []pathgrant.Path{{Path: canon(t, root), Access: pathgrant.AccessWrite, Tree: true}}
}

func TestGrantedAccessCannotReachProtectedSinks(t *testing.T) {
	outside := t.TempDir()
	proj := t.TempDir()

	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Label: "proj", Path: proj, IsPrimary: true}},
			ActiveRootID: "p"},
		Identity: tools.InvocationIdentity{SessionID: "chat-1"},
		Files:    tools.InvocationFiles{PathGrants: treeWriteGrants(t, outside)},
	}

	for name, path := range map[string]string{
		"git internals config": filepath.Join(outside, ".git", "config"),
		"git hooks":            filepath.Join(outside, ".git", "hooks", "pre-commit"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, path); err == nil {
				t.Fatalf("a grant must not open %s (%s)", name, path)
			}
		})
	}
}

func TestGrantedAccessStillResolvesOrdinaryPaths(t *testing.T) {
	outside := t.TempDir()
	proj := t.TempDir()

	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Label: "proj", Path: proj, IsPrimary: true}},
			ActiveRootID: "p"},
		Identity: tools.InvocationIdentity{SessionID: "chat-1"},
		Files:    tools.InvocationFiles{PathGrants: treeWriteGrants(t, outside)},
	}
	target := filepath.Join(outside, "notes", "todo.md")
	want := filepath.Join(canon(t, outside), "notes", "todo.md")
	res, err := projectpaths.ResolveWrite(context.Background(), nil, tctx, target)
	testutil.FailErr(t, "ResolveWrite granted path", err)
	if res.Abs != want {
		t.Fatalf("abs = %q want %q", res.Abs, want)
	}
	if !res.External {
		t.Fatal("a path resolved through a grant must be marked Granted")
	}
	if res.Root.Path == proj {
		t.Fatal("a granted path must not claim an attached root")
	}
}

func TestTreeGrantResolvesDescendantsAndExactDoesNot(t *testing.T) {
	folder := filepath.Join(filepath.VolumeName(os.TempDir())+string(filepath.Separator), "unattached", t.Name())
	proj := t.TempDir()
	child := filepath.Join(folder, "release.go")
	nested := filepath.Join(folder, "pkg", "client.go")
	sibling := filepath.Join(filepath.Dir(folder), "other.go")

	canonFolder := canon(t, folder)
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Label: "proj", Path: proj, IsPrimary: true}},
			ActiveRootID: "p"},
		Identity: tools.InvocationIdentity{SessionID: "chat-1"},
		Files:    tools.InvocationFiles{PathGrants: []pathgrant.Path{{Path: canonFolder, Access: pathgrant.AccessRead, Tree: true}}},
	}
	for _, path := range []string{folder, child, nested} {
		res, err := projectpaths.ResolveRead(context.Background(), nil, tctx, path)
		testutil.FailErr(t, "ResolveRead "+path, err)
		if !res.External || res.Root.Path != canonFolder {
			t.Fatalf("%s resolved through tree grant = %+v", path, res)
		}
	}
	if _, err := projectpaths.ResolveRead(context.Background(), nil, tctx, sibling); err == nil {
		t.Fatal("a sibling outside the tree must not resolve")
	}

	canonChild := canon(t, child)
	tctx.Files.PathGrants = []pathgrant.Path{{Path: canonChild, Access: pathgrant.AccessRead, Tree: false}}
	if _, err := projectpaths.ResolveRead(context.Background(), nil, tctx, nested); err == nil {
		t.Fatal("an exact file grant must not resolve a descendant")
	}
	res, err := projectpaths.ResolveRead(context.Background(), nil, tctx, child)
	testutil.FailErr(t, "ResolveRead exact file", err)
	if !res.External {
		t.Fatal("the exact granted file must still resolve")
	}
}

func TestGrantedAccessKeepsGovernanceReadable(t *testing.T) {
	outside := t.TempDir()
	proj := t.TempDir()
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Label: "proj", Path: proj, IsPrimary: true}},
			ActiveRootID: "p"},
		Identity: tools.InvocationIdentity{SessionID: "chat-1"},
		Files:    tools.InvocationFiles{PathGrants: treeWriteGrants(t, outside)},
	}
	// Policy files remain readable.
	if _, err := projectpaths.ResolveRead(context.Background(), nil, tctx,
		filepath.Join(outside, "AGENTS.md")); err != nil {
		t.Fatalf("reading policy through a grant should resolve: %v", err)
	}
}

// The state tree refuses grants with the code the approval gate reports, in
// both lanes. Sinks keep their own write code, and the agent workspaces the
// engine manages under the tree resolve through a grant like any other path.
func TestControlPlanePathsRefuseGrantsWithTheGateCode(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfg)
	proj := t.TempDir()

	tctx := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Label: "proj", Path: proj, IsPrimary: true}},
			ActiveRootID: "p"},
		Identity: tools.InvocationIdentity{SessionID: "chat-1"},
		Files:    tools.InvocationFiles{PathGrants: treeWriteGrants(t, cfg)},
	}
	expectCode := func(t *testing.T, err error, code string) {
		t.Helper()
		var reject *toolrejection.ToolReject
		if err == nil || !errors.As(err, &reject) || reject.Code.String() != code {
			t.Fatalf("err = %v want %s", err, code)
		}
	}
	for name, path := range map[string]string{
		"debug sessions":  filepath.Join(cfg, "debug", "sessions", "sidecar.log"),
		"installed skill": filepath.Join(cfg, "packs", "stock", "skills", "verify-a-change", "SKILL.md"),
		"skill reference": filepath.Join(cfg, "skills", "demo", "references", "r.md"),
		"host database":   filepath.Join(cfg, "store.db"),
		"host WAL":        filepath.Join(cfg, "store.db-wal"),
		"host SHM":        filepath.Join(cfg, "store.db-shm"),
		"host approvals":  filepath.Join(cfg, "approvals.yaml"),
		"host mcp":        filepath.Join(cfg, "mcp.yaml"),
		"host creds":      filepath.Join(cfg, "credential-vault.age"),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := projectpaths.ResolveRead(context.Background(), nil, tctx, path)
			expectCode(t, err, policycode.SandboxControlPlaneDenied.String())
			_, err = projectpaths.ResolveWrite(context.Background(), nil, tctx, path)
			expectCode(t, err, policycode.SandboxControlPlaneDenied.String())
		})
	}

	draft := filepath.Join(enginepaths.DraftsRootUnder(cfg), "p", "notes.md")
	testutil.FailErr(t, "mkdir draft", os.MkdirAll(filepath.Dir(draft), 0o755))
	res, err := projectpaths.ResolveRead(context.Background(), nil, tctx, draft)
	testutil.FailErr(t, "ResolveRead draft through grant", err)
	if !res.External {
		t.Fatal("an agent workspace under the state tree must resolve through its grant")
	}
}

func TestPathGrantsAreSessionScopedWithoutGlobalState(t *testing.T) {
	project := t.TempDir()
	outside := filepath.Join(filepath.VolumeName(os.TempDir())+string(filepath.Separator), "unattached", t.Name())
	target := filepath.Join(outside, "shared.txt")

	sessionWithGrant := tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Path: project, IsPrimary: true}}},
		Identity: tools.InvocationIdentity{SessionID: "chat-a"},
		Files:    tools.InvocationFiles{PathGrants: []pathgrant.Path{{Path: target, Access: pathgrant.AccessRead, Tree: false}}},
	}
	sessionWithoutGrant := tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "p", Path: project, IsPrimary: true}}},
		Identity: tools.InvocationIdentity{SessionID: "chat-b"},
	}

	resolved, err := projectpaths.ResolveRead(t.Context(), nil, sessionWithGrant, target)
	testutil.FailErr(t, "resolve granted session", err)
	if !resolved.External {
		t.Fatal("granted session did not resolve as external authority")
	}
	if _, err := projectpaths.ResolveWrite(t.Context(), nil, sessionWithGrant, target); err == nil {
		t.Fatal("read-only grant widened write authority")
	}
	if _, err := projectpaths.ResolveRead(t.Context(), nil, sessionWithoutGrant, target); err == nil {
		t.Fatal("ungranted session inherited another session's grant")
	}
}

// Access prepared for a file-change review alone does not authorise a change
// that review will not see; access a person granted does.
func TestReliesOnPreparedAccessOnlyWithoutAGrant(t *testing.T) {
	abs := canon(t, t.TempDir())
	grant := pathgrant.Path{Path: pathgrant.Canonical(abs), Access: pathgrant.AccessWrite}
	review := func(context.Context, []tools.FileChange) error { return nil }
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session-1"}}
	if projectpaths.ReliesOnPreparedAccess(tctx, abs) {
		t.Fatal("no prepared access reported as relied on")
	}
	tctx.Files.FileChangeReview = review
	tctx.Files.PreparedFileAccess = []pathgrant.Path{grant}
	if !projectpaths.ReliesOnPreparedAccess(tctx, abs) {
		t.Fatal("prepared-only write access was not reported")
	}
	tctx.Files.ApprovedFileAccess = []pathgrant.Path{grant}
	if projectpaths.ReliesOnPreparedAccess(tctx, abs) {
		t.Fatal("granted write access was reported as prepared only")
	}
}
