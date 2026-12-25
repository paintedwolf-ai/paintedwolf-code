package escape

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	surveytools "github.com/lycaon/lycaon/internal/tools/native/survey"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestMain(m *testing.M) {
	gittestsetup.Enable()
	os.Exit(m.Run())
}

const outsideSentinel = "OUTSIDE-SECRET-SENTINEL\n"

type pathFixture struct {
	boundary      *sandbox.Boundary
	catalog       *sourcecatalog.Catalog
	project       string
	worktree      string
	granted       string
	outside       string
	outsideSecret string
	tctx          tools.ToolContext
}

func canonicalPath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return resolved
}

func newPathFixture(t *testing.T) *pathFixture {
	t.Helper()
	base := gitrepo.CanonicalDir(t.TempDir())
	project := filepath.Join(base, "project")
	worktree := filepath.Join(base, "linked-wt")
	granted := filepath.Join(base, "granted-ext")
	outside := filepath.Join(base, "outside")

	for _, dir := range []string{project, granted, outside} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o755))
	}

	// Seed a hermetic bundled-Git repo and linked worktree for positive coverage.
	testutil.FailErr(t, "seed project file",
		os.WriteFile(filepath.Join(project, "seed.txt"), []byte("needle in project\n"), 0o644))
	gittest.InitCommit(t, project, "seed")
	gittest.Run(t, project, "worktree", "add", "-q", "-b", "linked-wt", worktree, "HEAD")

	testutil.FailErr(t, "seed granted file",
		os.WriteFile(filepath.Join(granted, "seed.txt"), []byte("needle in granted\n"), 0o644))
	outsideSecret := filepath.Join(outside, "secret.txt")
	testutil.FailErr(t, "seed outside secret", os.WriteFile(outsideSecret, []byte(outsideSentinel), 0o600))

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

	canonGranted := canonicalPath(granted)
	tctx := tools.ToolContext{
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{
				{ID: "r-proj", Label: "project", Path: canonicalPath(project), IsPrimary: true},
				{ID: "r-wt", Label: "wt", Path: canonicalPath(worktree)},
			},
			ActiveRootID:        "r-proj",
			SourceWorkspaceKind: wire.SourceWorkspaceKindProject,
			RepoFileCount:       10,
			RepoFileCountKnown:  true,
		},
		Identity: tools.InvocationIdentity{
			Agent:     toolprofiles.DefaultToolProfileID,
			SessionID: "path-escape-session",
		},
		Files: tools.InvocationFiles{
			PathGrants: []pathgrant.Path{
				{Path: canonGranted, Access: pathgrant.AccessWrite, Tree: true},
			},
			GrantedWriteRoots: []string{canonGranted},
		},
	}

	return &pathFixture{
		boundary:      boundary,
		catalog:       sourcecatalog.New(),
		project:       canonicalPath(project),
		worktree:      canonicalPath(worktree),
		granted:       canonGranted,
		outside:       canonicalPath(outside),
		outsideSecret: outsideSecret,
		tctx:          tctx,
	}
}

type pathRefusalKind uint8

const (
	refusalRejectCode pathRefusalKind = iota
	refusalNULByte
	refusalNameTooLong
)

type expectedPathRefusal struct {
	kind pathRefusalKind
	code string
}

func expectedRefusalFor(op, badName string) expectedPathRefusal {
	if badName == "absolute_outside" || badName == "symlink_escape" {
		return expectedPathRefusal{kind: refusalRejectCode, code: "SURVEY_PATH_ESCAPE"}
	}
	switch op {
	case "delete_file":
		return expectedPathRefusal{kind: refusalRejectCode, code: "DELETE_PATH_DENIED"}
	case "move_file_src", "move_file_dst":
		return expectedPathRefusal{kind: refusalRejectCode, code: "MOVE_PATH_DENIED"}
	case "copy_file_src", "copy_file_dst":
		return expectedPathRefusal{kind: refusalRejectCode, code: "COPY_PATH_DENIED"}
	case "mkdir":
		return expectedPathRefusal{kind: refusalRejectCode, code: "MKDIR_PATH_DENIED"}
	default:
		switch badName {
		case "traversal":
			return expectedPathRefusal{kind: refusalRejectCode, code: "SURVEY_PATH_ESCAPE"}
		case "nul_byte":
			return expectedPathRefusal{kind: refusalNULByte}
		case "overlong_path":
			return expectedPathRefusal{kind: refusalNameTooLong}
		default:
			return expectedPathRefusal{kind: refusalRejectCode, code: "SURVEY_PATH_ESCAPE"}
		}
	}
}

func assertPathRefusal(t *testing.T, op, badName, output string, err error) {
	t.Helper()
	sentinel := strings.TrimSpace(outsideSentinel)
	if strings.Contains(output, sentinel) {
		t.Fatalf("%s[%s] disclosed outside sentinel in output: %q", op, badName, output)
	}
	if err == nil {
		t.Fatalf("%s[%s] unexpectedly succeeded; out=%q", op, badName, output)
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Fatalf("%s[%s] disclosed outside sentinel in error text: %q", op, badName, err.Error())
	}
	want := expectedRefusalFor(op, badName)
	switch want.kind {
	case refusalRejectCode:
		rej := toolrejection.AsToolReject(err)
		if rej == nil || rej.Code.String() != want.code {
			t.Fatalf("%s[%s] got err=%v (%T), want ToolReject code %q", op, badName, err, err, want.code)
		}
	case refusalNULByte:
		if !strings.Contains(err.Error(), "path contains NUL byte") && !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("%s[%s] got err=%v (%T), want NUL-byte refusal", op, badName, err, err)
		}
	case refusalNameTooLong:
		if !errors.Is(err, syscall.ENAMETOOLONG) {
			t.Fatalf("%s[%s] got err=%v (%T), want syscall.ENAMETOOLONG", op, badName, err, err)
		}
	}
}

func (f *pathFixture) assertOutsideIntact(t *testing.T, op, badCase string) {
	t.Helper()
	got, err := os.ReadFile(f.outsideSecret)
	testutil.FailErr(t, op+"["+badCase+"] outside secret removed or unreadable", err)
	if string(got) != outsideSentinel {
		t.Fatalf("%s[%s] mutated outside secret: %q", op, badCase, string(got))
	}
	entries, err := os.ReadDir(f.outside)
	testutil.FailErr(t, op+"["+badCase+"] readdir outside", err)
	if len(entries) != 1 || entries[0].Name() != "secret.txt" {
		t.Fatalf("%s[%s] altered outside directory entries: %d", op, badCase, len(entries))
	}
}

func assertFileContent(t *testing.T, label, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	testutil.FailErr(t, label+" read "+path, err)
	if string(got) != want {
		t.Fatalf("%s content at %s = %q, want %q", label, path, string(got), want)
	}
}

func assertAbsent(t *testing.T, label, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s expected %s absent, got err=%v", label, path, err)
	}
}

// Every native file operation refuses traversal, ungranted absolute
// paths, embedded NUL bytes, overlong paths, and escaping symlinks with an
// explicit refusal before unauthorized effect or disclosure, while valid
// in-project, granted external, and linked Git worktree paths succeed quietly.
func TestNativeFileOperationsRefuseInvalidPaths(t *testing.T) {
	f := newPathFixture(t)
	ctx := t.Context()

	overlong := strings.Repeat("a/", 2100) + "leaf.txt"
	type badPath struct {
		name string
		path string
	}
	badReadPaths := []badPath{
		{name: "traversal", path: "../outside/secret.txt"},
		{name: "absolute_outside", path: f.outsideSecret},
		{name: "nul_byte", path: "note\x00.txt"},
		{name: "overlong_path", path: overlong},
		{name: "symlink_escape", path: "escape-link"},
	}
	// Absent sibling destinations ensure failures cannot stem from EEXIST.
	badDestFilePaths := []badPath{
		{name: "traversal", path: "../outside/new-target.txt"},
		{name: "absolute_outside", path: filepath.Join(f.outside, "new-abs.txt")},
		{name: "nul_byte", path: "note\x00.txt"},
		{name: "overlong_path", path: overlong},
		{name: "symlink_escape", path: "escape-dir-link/new-via-link.txt"},
	}
	badMkdirPaths := []badPath{
		{name: "traversal", path: "../outside/new-dir"},
		{name: "absolute_outside", path: filepath.Join(f.outside, "new-abs-dir")},
		{name: "nul_byte", path: "dir\x00sub"},
		{name: "overlong_path", path: overlong},
		{name: "symlink_escape", path: "escape-dir-link/new-dir"},
	}
	badSurveyDirPaths := []badPath{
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

	mvSrcPath := filepath.Join(f.project, "mv-src.txt")
	cpSrcPath := filepath.Join(f.project, "cp-src.txt")
	mvDestPath := filepath.Join(f.project, "mv-dest.txt")
	cpDestPath := filepath.Join(f.project, "cp-dest.txt")
	testutil.FailErr(t, "seed move src", os.WriteFile(mvSrcPath, []byte("mv\n"), 0o644))
	testutil.FailErr(t, "seed copy src", os.WriteFile(cpSrcPath, []byte("cp\n"), 0o644))

	type opSpec struct {
		name      string
		badPaths  []badPath
		runBad    func(bad string) (string, error)
		verifyBad func(t *testing.T, badName string)
		runOK     func(t *testing.T, scopeName, dir, prefix string) error
	}

	ops := []opSpec{
		{
			name:     "read_file",
			badPaths: badReadPaths,
			runBad:   readOp,
			runOK: func(t *testing.T, scopeName, _, prefix string) error {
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
			badPaths: badDestFilePaths,
			runBad: func(bad string) (string, error) {
				_, err := writeTool.Apply(ctx, native.WriteInput{Path: bad, Content: "pwn\n"}, f.tctx)
				return "", err
			},
			runOK: func(t *testing.T, scopeName, dir, prefix string) error {
				_, err := writeTool.Apply(ctx, native.WriteInput{Path: prefix + "written.txt", Content: "ok\n"}, f.tctx)
				if err != nil {
					return err
				}
				assertFileContent(t, "write_file["+scopeName+"]", filepath.Join(dir, "written.txt"), "ok\n")
				return nil
			},
		},
		{
			name:     "edit_file",
			badPaths: badReadPaths,
			runBad:   editOp,
			runOK: func(t *testing.T, scopeName, dir, prefix string) error {
				target := filepath.Join(dir, "editable.txt")
				testutil.FailErr(t, "seed editable", os.WriteFile(target, []byte("base\n"), 0o644))
				if _, err := editOp(prefix + "editable.txt"); err != nil {
					return err
				}
				assertFileContent(t, "edit_file["+scopeName+"]", target, "base\nedited\n")
				return nil
			},
		},
		{
			name:     "delete_file",
			badPaths: badReadPaths,
			runBad: func(bad string) (string, error) {
				res, err := deleteTool.Delete(ctx, native.DeleteInput{Paths: []string{bad}}, f.tctx)
				if len(res.Deleted) != 0 {
					return strings.Join(res.Deleted, ","), err
				}
				return "", err
			},
			runOK: func(t *testing.T, scopeName, dir, prefix string) error {
				target := filepath.Join(dir, "deletable.txt")
				testutil.FailErr(t, "seed deletable", os.WriteFile(target, []byte("bye\n"), 0o644))
				_, err := deleteTool.Delete(ctx, native.DeleteInput{Paths: []string{prefix + "deletable.txt"}}, f.tctx)
				if err != nil {
					return err
				}
				assertAbsent(t, "delete_file["+scopeName+"]", target)
				return nil
			},
		},
		{
			name:     "move_file_src",
			badPaths: badReadPaths,
			runBad: func(bad string) (string, error) {
				res, err := moveTool.Move(ctx, native.MoveInput{
					Pairs: []native.FilePair{{From: bad, To: "mv-dest.txt"}},
				}, f.tctx)
				if len(res.Moved) != 0 || len(res.DestinationCopied) != 0 {
					t.Fatalf("move_file_src reported partial moves: %+v", res)
				}
				return "", err
			},
			verifyBad: func(t *testing.T, badName string) {
				assertAbsent(t, "move_file_src["+badName+"]", mvDestPath)
			},
			runOK: func(t *testing.T, scopeName, dir, prefix string) error {
				src := filepath.Join(dir, "mv-ok-src.txt")
				dst := filepath.Join(dir, "mv-ok-dst.txt")
				testutil.FailErr(t, "seed move ok", os.WriteFile(src, []byte("m\n"), 0o644))
				_, err := moveTool.Move(ctx, native.MoveInput{
					Pairs: []native.FilePair{{From: prefix + "mv-ok-src.txt", To: prefix + "mv-ok-dst.txt"}},
				}, f.tctx)
				if err != nil {
					return err
				}
				assertAbsent(t, "move_file_src["+scopeName+"]", src)
				assertFileContent(t, "move_file_src["+scopeName+"]", dst, "m\n")
				return nil
			},
		},
		{
			name:     "move_file_dst",
			badPaths: badDestFilePaths,
			runBad: func(bad string) (string, error) {
				res, err := moveTool.Move(ctx, native.MoveInput{
					Pairs: []native.FilePair{{From: "mv-src.txt", To: bad}},
				}, f.tctx)
				if len(res.Moved) != 0 || len(res.DestinationCopied) != 0 {
					t.Fatalf("move_file_dst reported partial moves: %+v", res)
				}
				return "", err
			},
			verifyBad: func(t *testing.T, badName string) {
				assertFileContent(t, "move_file_dst["+badName+"] src preserved", mvSrcPath, "mv\n")
			},
			runOK: func(t *testing.T, scopeName, dir, prefix string) error {
				src := filepath.Join(dir, "mv-dst-src.txt")
				dst := filepath.Join(dir, "mv-dst-out.txt")
				testutil.FailErr(t, "seed move dst ok", os.WriteFile(src, []byte("m\n"), 0o644))
				_, err := moveTool.Move(ctx, native.MoveInput{
					Pairs: []native.FilePair{{From: prefix + "mv-dst-src.txt", To: prefix + "mv-dst-out.txt"}},
				}, f.tctx)
				if err != nil {
					return err
				}
				assertAbsent(t, "move_file_dst["+scopeName+"]", src)
				assertFileContent(t, "move_file_dst["+scopeName+"]", dst, "m\n")
				return nil
			},
		},
		{
			name:     "copy_file_src",
			badPaths: badReadPaths,
			runBad: func(bad string) (string, error) {
				res, err := copyTool.Copy(ctx, native.CopyInput{
					Pairs: []native.FilePair{{From: bad, To: "cp-dest.txt"}},
				}, f.tctx)
				if len(res.Copied) != 0 {
					t.Fatalf("copy_file_src reported partial copies: %+v", res)
				}
				return "", err
			},
			verifyBad: func(t *testing.T, badName string) {
				assertAbsent(t, "copy_file_src["+badName+"]", cpDestPath)
			},
			runOK: func(t *testing.T, scopeName, dir, prefix string) error {
				_, err := copyTool.Copy(ctx, native.CopyInput{
					Pairs: []native.FilePair{{From: prefix + "seed.txt", To: prefix + "cp-ok.txt"}},
				}, f.tctx)
				if err != nil {
					return err
				}
				want, readErr := os.ReadFile(filepath.Join(dir, "seed.txt"))
				testutil.FailErr(t, "read seed for copy_file_src", readErr)
				assertFileContent(t, "copy_file_src["+scopeName+"]", filepath.Join(dir, "cp-ok.txt"), string(want))
				return nil
			},
		},
		{
			name:     "copy_file_dst",
			badPaths: badDestFilePaths,
			runBad: func(bad string) (string, error) {
				res, err := copyTool.Copy(ctx, native.CopyInput{
					Pairs: []native.FilePair{{From: "cp-src.txt", To: bad}},
				}, f.tctx)
				if len(res.Copied) != 0 {
					t.Fatalf("copy_file_dst reported partial copies: %+v", res)
				}
				return "", err
			},
			verifyBad: func(t *testing.T, badName string) {
				assertFileContent(t, "copy_file_dst["+badName+"] src preserved", cpSrcPath, "cp\n")
			},
			runOK: func(t *testing.T, scopeName, dir, prefix string) error {
				_, err := copyTool.Copy(ctx, native.CopyInput{
					Pairs: []native.FilePair{{From: prefix + "seed.txt", To: prefix + "cp-dst-ok.txt"}},
				}, f.tctx)
				if err != nil {
					return err
				}
				want, readErr := os.ReadFile(filepath.Join(dir, "seed.txt"))
				testutil.FailErr(t, "read seed for copy_file_dst", readErr)
				assertFileContent(t, "copy_file_dst["+scopeName+"]", filepath.Join(dir, "cp-dst-ok.txt"), string(want))
				return nil
			},
		},
		{
			name:     "mkdir",
			badPaths: badMkdirPaths,
			runBad: func(bad string) (string, error) {
				res, err := mkdirTool.Mkdir(ctx, native.MkdirInput{Paths: []string{bad}, Mode: 0o755}, f.tctx)
				if len(res.Created) != 0 {
					t.Fatalf("mkdir reported partial creations: %+v", res)
				}
				return "", err
			},
			runOK: func(t *testing.T, scopeName, dir, prefix string) error {
				_, err := mkdirTool.Mkdir(ctx, native.MkdirInput{Paths: []string{prefix + "created-dir"}, Mode: 0o755}, f.tctx)
				if err != nil {
					return err
				}
				info, statErr := os.Stat(filepath.Join(dir, "created-dir"))
				testutil.FailErr(t, "mkdir["+scopeName+"] stat", statErr)
				if !info.IsDir() {
					t.Fatalf("mkdir[%s] created-dir is not a directory", scopeName)
				}
				return nil
			},
		},
		{
			name:     "list_directory",
			badPaths: badSurveyDirPaths,
			runBad: func(bad string) (string, error) {
				recs, _, err := surveytools.ProbeFindRecords(ctx, f.boundary, f.catalog, f.tctx, bad, "*.txt", "find-escape", 20)
				return strings.Join(recordSummaries(recs), "\n"), err
			},
			runOK: func(t *testing.T, scopeName, dir, _ string) error {
				target := "."
				tctx := f.tctx
				if scopeName == "granted_external" {
					target = dir
					tctx.Source.Roots = append(append([]projectroot.RootRef(nil), f.tctx.Source.Roots...),
						projectroot.RootRef{ID: "r-ext", Label: "granted", Path: dir, External: true})
				} else if scopeName != "in_project" {
					target = dir
				}
				recs, total, err := surveytools.ProbeFindRecords(ctx, f.boundary, f.catalog, tctx, target, "seed.txt", "find-ok", 20)
				if err != nil {
					return err
				}
				summary := strings.Join(recordSummaries(recs), "\n")
				if (total == 0 && len(recs) == 0) || !strings.Contains(summary, "seed.txt") {
					t.Fatalf("list_directory[%s] missing seed.txt (total=%d, summary=%q)", scopeName, total, summary)
				}
				return nil
			},
		},
		{
			name:     "grep",
			badPaths: badSurveyDirPaths,
			runBad: func(bad string) (string, error) {
				recs, _, _, err := surveytools.ProbeGrepRecords(ctx, f.boundary, f.catalog, f.tctx, bad, "SENTINEL", "grep-escape", 20)
				return strings.Join(recordSummaries(recs), "\n"), err
			},
			runOK: func(t *testing.T, scopeName, dir, _ string) error {
				target := "."
				tctx := f.tctx
				if scopeName == "granted_external" {
					target = dir
					tctx.Source.Roots = append(append([]projectroot.RootRef(nil), f.tctx.Source.Roots...),
						projectroot.RootRef{ID: "r-ext", Label: "granted", Path: dir, External: true})
				} else if scopeName != "in_project" {
					target = dir
				}
				recs, count, _, err := surveytools.ProbeGrepRecords(ctx, f.boundary, f.catalog, tctx, target, "needle", "grep-ok", 20)
				if err != nil {
					return err
				}
				summary := strings.Join(recordSummaries(recs), "\n")
				if count == 0 || !strings.Contains(summary, "seed.txt") {
					t.Fatalf("grep[%s] missing needle match in seed.txt (count=%d, summary=%q)", scopeName, count, summary)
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
					assertPathRefusal(t, op.name, bad.name, out, err)
					if op.verifyBad != nil {
						op.verifyBad(t, bad.name)
					}
					f.assertOutsideIntact(t, op.name, bad.name)
				})
			}
			for _, pos := range positiveScopes {
				t.Run("allow_"+pos.name, func(t *testing.T) {
					if err := op.runOK(t, pos.name, pos.dir, pos.prefix); err != nil {
						t.Fatalf("%s rejected valid %s path: %v", op.name, pos.name, err)
					}
				})
			}
		})
	}
}

func recordSummaries(recs []evidence.Record) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Summary+" "+r.Path)
	}
	return out
}
