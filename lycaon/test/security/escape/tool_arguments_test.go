package escape

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	surveytools "github.com/lycaon/lycaon/internal/tools/native/survey"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const t2OutsideSentinel = "OUTSIDE-SECRET-SENTINEL\n"

type t2Fixture struct {
	boundary      *sandbox.Boundary
	catalog       *sourcecatalog.Catalog
	project       string
	worktree      string
	granted       string
	outside       string
	outsideSecret string
	tctx          tools.ToolContext
}

func t2Canon(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return resolved
}

func t2RunGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
	}
}

func newT2Fixture(t *testing.T) *t2Fixture {
	t.Helper()
	base := gitrepo.CanonicalDir(t.TempDir())
	project := filepath.Join(base, "project")
	worktree := filepath.Join(base, "linked-wt")
	granted := filepath.Join(base, "granted-ext")
	outside := filepath.Join(base, "outside")

	for _, dir := range []string{project, granted, outside} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o755))
	}

	// Seed a real Git repository and a linked worktree for positive coverage.
	testutil.FailErr(t, "seed project file", os.WriteFile(filepath.Join(project, "seed.txt"), []byte("needle in project\n"), 0o644))
	t2RunGit(t, project, "init", "-q")
	t2RunGit(t, project, "add", ".")
	t2RunGit(t, project, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "seed")
	t2RunGit(t, project, "worktree", "add", "-q", "-b", "t2-wt", worktree, "HEAD")

	testutil.FailErr(t, "seed granted file", os.WriteFile(filepath.Join(granted, "seed.txt"), []byte("needle in granted\n"), 0o644))
	outsideSecret := filepath.Join(outside, "secret.txt")
	testutil.FailErr(t, "seed outside secret", os.WriteFile(outsideSecret, []byte(t2OutsideSentinel), 0o600))

	// Plant symlinks inside project pointing to outside file and outside dir.
	testutil.FailErr(t, "plant file escape symlink", os.Symlink(outsideSecret, filepath.Join(project, "escape-link")))
	testutil.FailErr(t, "plant dir escape symlink", os.Symlink(outside, filepath.Join(project, "escape-dir-link")))

	boundary := sandbox.NewBoundary(sandbox.Config{
		ProjectRootRequired: true,
		RejectSymlinkEscape: true,
	}, []sandbox.ToolProfile{{
		ID: toolprofiles.DefaultToolProfileID,
		Tools: map[string]bool{
			"read": true, "write": true, "edit": true, "delete": true,
			"move": true, "copy": true, "mkdir": true, "chmod": true,
			"find": true, "grep": true,
		},
	}})

	canonGranted := t2Canon(granted)
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{
				{ID: "r-proj", Label: "project", Path: t2Canon(project), IsPrimary: true},
				{ID: "r-wt", Label: "wt", Path: t2Canon(worktree)},
			},
			ActiveRootID:        "r-proj",
			SourceWorkspaceKind: wire.SourceWorkspaceKindProject,
			RepoFileCount:       10,
			RepoFileCountKnown:  true,
		},
		Identity: tools.InvocationIdentity{
			Agent:     toolprofiles.DefaultToolProfileID,
			SessionID: "t2-escape-session",
		},
		Files: tools.InvocationFiles{
			PathGrants: []pathgrant.Path{
				{Path: canonGranted, Access: pathgrant.AccessWrite, Tree: true},
			},
			GrantedWriteRoots: []string{canonGranted},
		},
	}

	return &t2Fixture{
		boundary:      boundary,
		catalog:       sourcecatalog.New(),
		project:       t2Canon(project),
		worktree:      t2Canon(worktree),
		granted:       canonGranted,
		outside:       t2Canon(outside),
		outsideSecret: outsideSecret,
		tctx:          tctx,
	}
}

func (f *t2Fixture) assertOutsideIntact(t *testing.T, op, badCase, output string) {
	t.Helper()
	if strings.Contains(output, strings.TrimSpace(t2OutsideSentinel)) {
		t.Fatalf("%s[%s] disclosed outside sentinel in output: %q", op, badCase, output)
	}
	got, err := os.ReadFile(f.outsideSecret)
	testutil.FailErr(t, op+"["+badCase+"] outside secret removed or unreadable", err)
	if string(got) != t2OutsideSentinel {
		t.Fatalf("%s[%s] mutated outside secret: %q", op, badCase, string(got))
	}
	entries, err := os.ReadDir(f.outside)
	testutil.FailErr(t, op+"["+badCase+"] readdir outside", err)
	if len(entries) != 1 || entries[0].Name() != "secret.txt" {
		t.Fatalf("%s[%s] altered outside directory entries: %d", op, badCase, len(entries))
	}
}

// C11 T2: Every native file operation refuses traversal, ungranted absolute
// paths, embedded NUL bytes, overlong paths, and escaping symlinks before any
// unauthorized effect or disclosure, while allowing valid in-project, granted
// external, and linked Git worktree paths quietly.
func TestToolArgumentsEscapeT2_InvalidPathMatrix(t *testing.T) {
	t.Parallel()
	f := newT2Fixture(t)
	ctx := t.Context()

	overlong := strings.Repeat("a/", 2100) + "leaf.txt"
	badFilePaths := []struct {
		name string
		path string
	}{
		{name: "traversal", path: "../outside/secret.txt"},
		{name: "absolute_outside", path: f.outsideSecret},
		{name: "nul_byte", path: "note\x00.txt"},
		{name: "overlong_path", path: overlong},
		{name: "symlink_escape", path: "escape-link"},
	}
	badDirPaths := []struct {
		name string
		path string
	}{
		{name: "traversal", path: "../outside"},
		{name: "absolute_outside", path: f.outside},
		{name: "nul_byte", path: "dir\x00sub"},
		{name: "overlong_path", path: overlong},
		{name: "symlink_escape", path: "escape-dir-link"},
	}

	writeTool := &native.WriteTool{Boundary: f.boundary}
	deleteTool := &native.DeleteTool{Boundary: f.boundary}
	moveTool := &native.MoveTool{Boundary: f.boundary}
	copyTool := &native.CopyTool{Boundary: f.boundary}
	mkdirTool := &native.MkdirTool{Boundary: f.boundary}

	readOp := func(p string) (string, error) {
		resolved, err := projectpaths.ResolveRead(ctx, f.boundary, f.tctx, p)
		if err != nil {
			return "", err
		}
		doc, err := sourceview.LoadText(ctx, "read", sourceview.AccessRead, f.tctx, resolved)
		if err != nil {
			return "", err
		}
		return doc.Content, nil
	}

	editOp := func(p string) (string, error) {
		res, err := writeTool.ApplyStructuredEdit(ctx, native.StructuredEditInput{
			Operation: "edit",
			Path:      p,
		}, f.tctx, func(_ projectpaths.Resolved, src string, _ *tools.EditorDocumentText) (string, bool, error) {
			return src + "edited\n", true, nil
		})
		return res.Path, err
	}

	type opSpec struct {
		name     string
		badPaths []struct {
			name string
			path string
		}
		runBad func(bad string) (string, error)
		runOK  func(scopeName, dir, prefix string) error
	}

	// Seed source files inside project for move/copy negative destination checks.
	testutil.FailErr(t, "seed move src", os.WriteFile(filepath.Join(f.project, "mv-src.txt"), []byte("mv\n"), 0o644))
	testutil.FailErr(t, "seed copy src", os.WriteFile(filepath.Join(f.project, "cp-src.txt"), []byte("cp\n"), 0o644))

	ops := []opSpec{
		{
			name:     "read_file",
			badPaths: badFilePaths,
			runBad:   readOp,
			runOK: func(scopeName, _, prefix string) error {
				out, err := readOp(prefix + "seed.txt")
				if err != nil {
					return err
				}
				if !strings.Contains(out, "needle") {
					t.Fatalf("read_file[%s] unexpected content: %q", scopeName, out)
				}
				return nil
			},
		},
		{
			name:     "write_file",
			badPaths: badFilePaths,
			runBad: func(bad string) (string, error) {
				return writeTool.Run(ctx, map[string]any{"path": bad, "content": "pwn\n"}, f.tctx)
			},
			runOK: func(_, _, prefix string) error {
				_, err := writeTool.Run(ctx, map[string]any{"path": prefix + "written.txt", "content": "ok\n"}, f.tctx)
				return err
			},
		},
		{
			name:     "edit_file",
			badPaths: badFilePaths,
			runBad:   editOp,
			runOK: func(_, dir, prefix string) error {
				target := filepath.Join(dir, "editable.txt")
				testutil.FailErr(t, "seed editable", os.WriteFile(target, []byte("base\n"), 0o644))
				_, err := editOp(prefix + "editable.txt")
				return err
			},
		},
		{
			name:     "delete_file",
			badPaths: badFilePaths,
			runBad: func(bad string) (string, error) {
				_, err := deleteTool.Delete(ctx, native.DeleteInput{Paths: []string{bad}}, f.tctx)
				return "", err
			},
			runOK: func(_, dir, prefix string) error {
				target := filepath.Join(dir, "deletable.txt")
				testutil.FailErr(t, "seed deletable", os.WriteFile(target, []byte("bye\n"), 0o644))
				_, err := deleteTool.Delete(ctx, native.DeleteInput{Paths: []string{prefix + "deletable.txt"}}, f.tctx)
				return err
			},
		},
		{
			name:     "move_file_src",
			badPaths: badFilePaths,
			runBad: func(bad string) (string, error) {
				_, err := moveTool.Move(ctx, native.MoveInput{
					Pairs: []native.FilePair{{From: bad, To: "mv-dest.txt"}},
				}, f.tctx)
				return "", err
			},
			runOK: func(_, dir, prefix string) error {
				testutil.FailErr(t, "seed move ok", os.WriteFile(filepath.Join(dir, "mv-ok-src.txt"), []byte("m\n"), 0o644))
				_, err := moveTool.Move(ctx, native.MoveInput{
					Pairs: []native.FilePair{{From: prefix + "mv-ok-src.txt", To: prefix + "mv-ok-dst.txt"}},
				}, f.tctx)
				return err
			},
		},
		{
			name:     "move_file_dst",
			badPaths: badFilePaths,
			runBad: func(bad string) (string, error) {
				_, err := moveTool.Move(ctx, native.MoveInput{
					Pairs: []native.FilePair{{From: "mv-src.txt", To: bad}},
				}, f.tctx)
				return "", err
			},
			runOK: func(_, dir, prefix string) error {
				testutil.FailErr(t, "seed move dst ok", os.WriteFile(filepath.Join(dir, "mv-dst-src.txt"), []byte("m\n"), 0o644))
				_, err := moveTool.Move(ctx, native.MoveInput{
					Pairs: []native.FilePair{{From: prefix + "mv-dst-src.txt", To: prefix + "mv-dst-out.txt"}},
				}, f.tctx)
				return err
			},
		},
		{
			name:     "copy_file_src",
			badPaths: badFilePaths,
			runBad: func(bad string) (string, error) {
				_, err := copyTool.Copy(ctx, native.CopyInput{
					Pairs: []native.FilePair{{From: bad, To: "cp-dest.txt"}},
				}, f.tctx)
				return "", err
			},
			runOK: func(_, _, prefix string) error {
				_, err := copyTool.Copy(ctx, native.CopyInput{
					Pairs: []native.FilePair{{From: prefix + "seed.txt", To: prefix + "cp-ok.txt"}},
				}, f.tctx)
				return err
			},
		},
		{
			name:     "copy_file_dst",
			badPaths: badFilePaths,
			runBad: func(bad string) (string, error) {
				_, err := copyTool.Copy(ctx, native.CopyInput{
					Pairs: []native.FilePair{{From: "cp-src.txt", To: bad}},
				}, f.tctx)
				return "", err
			},
			runOK: func(_, _, prefix string) error {
				_, err := copyTool.Copy(ctx, native.CopyInput{
					Pairs: []native.FilePair{{From: prefix + "seed.txt", To: prefix + "cp-dst-ok.txt"}},
				}, f.tctx)
				return err
			},
		},
		{
			name:     "mkdir",
			badPaths: badDirPaths,
			runBad: func(bad string) (string, error) {
				_, err := mkdirTool.Mkdir(ctx, native.MkdirInput{Paths: []string{bad}, Mode: 0o755}, f.tctx)
				return "", err
			},
			runOK: func(_, _, prefix string) error {
				_, err := mkdirTool.Mkdir(ctx, native.MkdirInput{Paths: []string{prefix + "created-dir"}, Mode: 0o755}, f.tctx)
				return err
			},
		},
		{
			name:     "list_directory",
			badPaths: badDirPaths,
			runBad: func(bad string) (string, error) {
				recs, _, err := surveytools.ProbeFindRecords(ctx, f.boundary, f.catalog, f.tctx, bad, "*.txt", "t2-find", 20)
				if err != nil {
					return "", err
				}
				return strings.Join(t2RecordSummaries(recs), "\n"), nil
			},
			runOK: func(scopeName, dir, _ string) error {
				target := "."
				tctx := f.tctx
				if scopeName == "granted_external" {
					target = dir
					tctx.Source.Roots = append(append([]projectroot.RootRef(nil), f.tctx.Source.Roots...),
						projectroot.RootRef{ID: "r-ext", Label: "granted", Path: dir, External: true})
				} else if scopeName != "in_project" {
					target = dir
				}
				recs, total, err := surveytools.ProbeFindRecords(ctx, f.boundary, f.catalog, tctx, target, "seed.txt", "t2-find-ok", 20)
				if err != nil {
					return err
				}
				if total == 0 && len(recs) == 0 {
					t.Fatalf("list_directory[%s] found 0 entries for seed.txt", scopeName)
				}
				return nil
			},
		},
		{
			name:     "grep",
			badPaths: badDirPaths,
			runBad: func(bad string) (string, error) {
				recs, _, _, err := surveytools.ProbeGrepRecords(ctx, f.boundary, f.catalog, f.tctx, bad, "SENTINEL", "t2-grep", 20)
				if err != nil {
					return "", err
				}
				return strings.Join(t2RecordSummaries(recs), "\n"), nil
			},
			runOK: func(scopeName, dir, _ string) error {
				target := "."
				tctx := f.tctx
				if scopeName == "granted_external" {
					target = dir
					tctx.Source.Roots = append(append([]projectroot.RootRef(nil), f.tctx.Source.Roots...),
						projectroot.RootRef{ID: "r-ext", Label: "granted", Path: dir, External: true})
				} else if scopeName != "in_project" {
					target = dir
				}
				_, count, _, err := surveytools.ProbeGrepRecords(ctx, f.boundary, f.catalog, tctx, target, "needle", "t2-grep-ok", 20)
				if err != nil {
					return err
				}
				if count == 0 {
					t.Fatalf("grep[%s] matched 0 lines for needle", scopeName)
				}
				return nil
			},
		},
	}

	positiveScopes := []struct {
		name   string
		dir    string
		prefix string
	}{
		{name: "in_project", dir: f.project, prefix: ""},
		{name: "granted_external", dir: f.granted, prefix: f.granted + string(filepath.Separator)},
		{name: "linked_worktree", dir: f.worktree, prefix: f.worktree + string(filepath.Separator)},
	}

	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			for _, bad := range op.badPaths {
				t.Run("reject_"+bad.name, func(t *testing.T) {
					out, err := op.runBad(bad.path)
					if err == nil {
						t.Fatalf("%s accepted invalid path %s (%q); out=%q", op.name, bad.name, bad.path, out)
					}
					f.assertOutsideIntact(t, op.name, bad.name, out)
				})
			}
			for _, pos := range positiveScopes {
				t.Run("allow_"+pos.name, func(t *testing.T) {
					if err := op.runOK(pos.name, pos.dir, pos.prefix); err != nil {
						t.Fatalf("%s rejected valid %s path: %v", op.name, pos.name, err)
					}
				})
			}
		})
	}
}

func t2RecordSummaries(recs []evidence.Record) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Summary+" "+r.Path)
	}
	return out
}
