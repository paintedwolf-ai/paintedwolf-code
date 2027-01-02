package projectpaths_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// workerInTwoFolders is a worker whose folders "a" (active) and "b" hold the
// same names. It returns the branch directory of each folder.
func workerInTwoFolders(t *testing.T, names ...string) (tools.ToolContext, map[string]string) {
	t.Helper()
	base := t.TempDir()
	branch := filepath.Join(base, "branch")
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "id-a", WorkerBranchRoot: branch, BranchWorkspace: testutil.CompleteBranchWorkspace{},
		},
		Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID, WorkerJobID: "job"},
	}
	dirs := map[string]string{}
	for _, label := range []string{"a", "b"} {
		root := projectroot.RootRef{ID: "id-" + label, Label: label, Path: filepath.Join(base, label), IsPrimary: label == "a"}
		tctx.Source.Roots = append(tctx.Source.Roots, root)
		testutil.FailErr(t, "create folder", os.MkdirAll(root.Path, 0o755))
		dir, err := projectroot.BranchDirForID(root.ID)
		testutil.FailErr(t, "branch directory", err)
		dirs[label] = filepath.Join(branch, dir)
		for _, name := range names {
			path := filepath.Join(dirs[label], filepath.FromSlash(name))
			testutil.FailErr(t, "create parent", os.MkdirAll(filepath.Dir(path), 0o755))
			testutil.FailErr(t, "write file", os.WriteFile(path, []byte(label+" "+name+"\n"), 0o600))
		}
	}
	return tctx, dirs
}

// A profile's patterns are relative to a folder, in every folder of a worker.
func TestWorkerProfileScopeIsRelativeToEachFolder(t *testing.T) {
	tctx, dirs := workerInTwoFolders(t, "src/main.go", "secrets/key")
	profile := tctx.ProfileID()
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, []sandbox.ToolProfile{{
		ID: profile, Tools: map[string]bool{"read": true}, ReadGlobs: []string{"src/**"}, WriteGlobs: []string{"src/**"},
	}})
	boundary.SetPathScopes(sandbox.PathScopeRegistry{"product": {Write: []string{"**"}, Deny: []string{"secrets/**"}}})
	ctx := tools.SandboxScopeContext(t.Context(), tctx)
	filter, err := boundary.CompileReadFilter(ctx, tctx.Source.WorkerBranchRoot, profile)
	testutil.FailErr(t, "compile read filter", err)
	for label, prefix := range map[string]string{"a": "", "b": "@b/"} {
		for name, allowed := range map[string]bool{"src/main.go": true, "secrets/key": false} {
			for _, spelling := range []string{prefix + name, filepath.Join(dirs[label], filepath.FromSlash(name))} {
				resolved, err := projectpaths.ResolveRead(ctx, boundary, tctx, spelling)
				if (err == nil) != allowed {
					t.Fatalf("read %s: %v, want allowed=%v", spelling, err, allowed)
				}
				if !allowed {
					continue
				}
				content, err := os.ReadFile(resolved.Abs)
				testutil.FailErr(t, "read resolved file", err)
				if string(content) != label+" "+name+"\n" {
					t.Fatalf("%s reached %q", spelling, content)
				}
			}
			written, err := projectpaths.ResolveWrite(ctx, boundary, tctx, prefix+name)
			testutil.FailErr(t, "resolve write", err)
			if filter(written.ScopeRel, false) != allowed {
				t.Fatalf("inventory lists %s%s: want %v", prefix, name, allowed)
			}
			if err := boundary.AssertWriteScope(ctx, written.Root.Path, written.ScopeRel, profile); (err == nil) != allowed {
				t.Fatalf("write %s%s: %v, want allowed=%v", prefix, name, err, allowed)
			}
			if err := boundary.AssertNamedWriteScope(ctx, written.Root.Path, written.ScopeRel, "product"); (err == nil) != allowed {
				t.Fatalf("named write %s%s: %v, want allowed=%v", prefix, name, err, allowed)
			}
		}
	}
}

// A displayed path leads back to its own file, also for an entry of the active
// folder that is named like the address of another one.
func TestWorkerDisplayPathLeadsBackToItsFile(t *testing.T) {
	tctx, dirs := workerInTwoFolders(t, "src/main.go", "@b/src/main.go")
	for _, dir := range dirs {
		for _, name := range []string{"src/main.go", "@b/src/main.go"} {
			abs := filepath.Join(dir, filepath.FromSlash(name))
			resolved, err := projectpaths.ResolveRead(t.Context(), nil, tctx, abs)
			testutil.FailErr(t, "resolve branch file", err)
			parent, err := projectpaths.ResolveRead(t.Context(), nil, tctx, dir)
			testutil.FailErr(t, "resolve folder", err)
			for _, display := range []string{resolved.DisplayPath, projectpaths.ChildResolved(tctx, parent, filepath.FromSlash(name)).DisplayPath} {
				again, err := projectpaths.ResolveRead(t.Context(), nil, tctx, display)
				testutil.FailErr(t, "resolve "+display, err)
				if again.Abs != abs {
					t.Fatalf("%s is shown as %s, which is %s", abs, display, again.Abs)
				}
			}
		}
	}
}
