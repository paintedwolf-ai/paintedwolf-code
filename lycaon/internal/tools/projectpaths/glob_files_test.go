//go:build darwin || linux

package projectpaths_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/osrefusal"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestGlobFilesMatchConfinedLogicalPaths(t *testing.T) {
	tc, root := readSessionContext(t)
	outside := t.TempDir()
	for _, file := range []string{filepath.Join(root, ".hidden.go"), filepath.Join(root, "pkg", "deep", "c.go"), filepath.Join(outside, "o.go")} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(file), 0o755))
		testutil.FailErr(t, "write", os.WriteFile(file, nil, 0o600))
	}
	testutil.FailErr(t, "link inside", os.Symlink("pkg", filepath.Join(root, "inner")))
	testutil.FailErr(t, "link outside", os.Symlink(outside, filepath.Join(root, "escape")))
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "program paths", err)
	files := projectpaths.GlobFiles{Paths: paths}
	cases := []struct {
		pattern string
		want    []string
	}{
		{"*.go", []string{"a.go"}},
		{".*.go", []string{".hidden.go"}},
		{"*", []string{"a.go", "escape", "inner", "pkg"}},
		{"*/", []string{"pkg/"}},
		{"pkg/*.go", []string{"pkg/b.go"}},
		{"**/*.go", []string{"a.go", "pkg/b.go", "pkg/deep/c.go"}},
		{"inner/*.go", nil},
		{"escape/*", nil},
		{"@ws/*.go", nil},
		{"./p*/b.go", []string{"./pkg/b.go"}},
		{filepath.ToSlash(root) + "/*.go", []string{filepath.ToSlash(root) + "/a.go"}},
		{"@scratch/*", nil},
		{"missing/*.go", nil},
	}
	for _, c := range cases {
		t.Run(c.pattern, func(t *testing.T) {
			budget := commandsurface.GlobBudget{Matches: 100, Visits: 100}
			got, err := commandsurface.MatchGlob(t.Context(), files, c.pattern, &budget)
			testutil.FailErr(t, "match "+c.pattern, err)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("%s matched %q, want %q", c.pattern, got, c.want)
			}
		})
	}
	tc.Files.ApprovedFileAccess = []pathgrant.Path{
		{Path: fspath.CanonicalPath(outside), Access: pathgrant.AccessRead},
		{Path: fspath.CanonicalPath(filepath.Join(outside, "o.go")), Access: pathgrant.AccessRead},
	}
	paths, err = projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "program paths with reviewed read paths", err)
	budget := commandsurface.GlobBudget{Matches: 100, Visits: 100}
	got, err := commandsurface.MatchGlob(t.Context(), projectpaths.GlobFiles{Paths: paths}, filepath.ToSlash(outside)+"/*.go", &budget)
	testutil.FailErr(t, "match under reviewed directory", err)
	if !reflect.DeepEqual(got, []string{filepath.ToSlash(outside) + "/o.go"}) {
		t.Fatalf("reviewed exact read paths matched %q", got)
	}
}

func TestGlobFilesReachRootsThroughLinkedParents(t *testing.T) {
	target := t.TempDir()
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(target, "ws", "pkg"), 0o755))
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(target, "ws", "a.go"), nil, 0o600))
	linked := filepath.Join(t.TempDir(), "linked")
	testutil.FailErr(t, "link parent", os.Symlink(target, linked))
	testutil.FailErr(t, "link below root", os.Symlink("..", filepath.Join(target, "ws", "up")))
	root := filepath.Join(linked, "ws")
	tc := tools.ToolContext{
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "ws", Path: root, IsPrimary: true}}, ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID},
	}
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "program paths", err)
	files := projectpaths.GlobFiles{Paths: paths}
	spelled := filepath.ToSlash(root)
	canonical := filepath.ToSlash(fspath.CanonicalPath(root))
	for pattern, want := range map[string][]string{
		spelled + "/*.go":    {spelled + "/a.go"},
		canonical + "/*.go":  {canonical + "/a.go"},
		spelled + "/*/":      {spelled + "/pkg/"},
		spelled + "/up/ws/*": nil,
		spelled + "/up/*":    nil,
		"@ws/up/ws/a.go*":    nil,
	} {
		budget := commandsurface.GlobBudget{Matches: 100, Visits: 100}
		got, err := commandsurface.MatchGlob(t.Context(), files, pattern, &budget)
		testutil.FailErr(t, "match "+pattern, err)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s matched %q, want %q", pattern, got, want)
		}
	}
}

func TestGlobFilesKeepCancellationAndLimits(t *testing.T) {
	tc, _ := readSessionContext(t)
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "program paths", err)
	files := projectpaths.GlobFiles{Paths: paths}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for name, probe := range map[string]func() error{
		"list":  func() error { _, err := files.ListDir(ctx, "", 10); return err },
		"entry": func() error { _, _, err := files.Entry(ctx, "a.go"); return err },
		"admit": func() error { _, err := files.Admit(ctx, "a.go"); return err },
	} {
		if err := probe(); !errors.Is(err, context.Canceled) {
			t.Errorf("%s under a canceled context: %v", name, err)
		}
	}
	operand := filepath.Join("pkg", strings.Repeat("x", 1<<18))
	var pathErr *projectpaths.PathError
	if _, _, err := files.Entry(t.Context(), operand); !errors.As(err, &pathErr) || pathErr.LimitID != "argument_bytes" {
		t.Fatalf("oversized literal component: %v", err)
	}
	if entry, found, err := files.Entry(t.Context(), "/dev/null"); err != nil || found || entry.Dir {
		t.Fatalf("null device entry = %+v %v %v", entry, found, err)
	}
	if ok, err := files.Admit(t.Context(), "/dev/null"); err != nil || ok {
		t.Fatalf("null device admitted = %v %v", ok, err)
	}
	if entries, err := files.ListDir(t.Context(), "a.go", 10); err != nil || len(entries) != 0 {
		t.Fatalf("file listed as a directory: %v %v", entries, err)
	}
}

func TestGlobFilesOutsideReadableAndRefused(t *testing.T) {
	tc, _ := readSessionContext(t)
	outsideParent := t.TempDir()
	readable := filepath.Join(outsideParent, "nested", "notes")
	refused := filepath.Join(outsideParent, "blocked", "secret")
	for _, f := range []string{filepath.Join(readable, "a.go"), filepath.Join(refused, "b.go")} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(f), 0o755))
		testutil.FailErr(t, "write", os.WriteFile(f, []byte("package p\n"), 0o600))
	}

	// Refused outside folder surfaces its structured refusal instead of no match.
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "program paths", err)
	budget := commandsurface.GlobBudget{Matches: 100, Visits: 100}
	_, err = commandsurface.MatchGlob(t.Context(), projectpaths.GlobFiles{Paths: paths}, filepath.ToSlash(refused)+"/*.go", &budget)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) {
		t.Fatalf("refused outside glob error = %v, want *toolrejection.ToolReject", err)
	}

	// Readable outside folder under a separate parent chain matches by the same check as ls and find.
	tc.Files.ReadRoots = []string{fspath.CanonicalPath(readable)}
	paths, err = projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "program paths with read root", err)
	budget = commandsurface.GlobBudget{Matches: 100, Visits: 100}
	got, err := commandsurface.MatchGlob(t.Context(), projectpaths.GlobFiles{Paths: paths}, filepath.ToSlash(readable)+"/*.go", &budget)
	testutil.FailErr(t, "match readable outside folder", err)
	want := []string{filepath.ToSlash(readable) + "/a.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("readable outside glob = %q, want %q", got, want)
	}
}

func TestGlobFilesOnlyReportRefusedAlternativesWithoutAMatch(t *testing.T) {
	tc, _ := readSessionContext(t)
	parent := fspath.CanonicalPath(t.TempDir())
	grant := func(path string) {
		tc.Files.ApprovedFileAccess = append(tc.Files.ApprovedFileAccess, pathgrant.Path{Path: path, Access: pathgrant.AccessRead})
	}
	grant(parent)
	for _, name := range []string{"a", "b"} {
		dir := filepath.Join(parent, name)
		config := filepath.Join(dir, "config")
		testutil.FailErr(t, "create directory", os.MkdirAll(config, 0o755))
		testutil.FailErr(t, "create operand", os.WriteFile(filepath.Join(config, "x"), nil, 0o600))
		grant(dir)
	}
	grant(filepath.Join(parent, "b", "config"))
	want := filepath.Join(parent, "b", "config", "x")
	grant(want)
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "bind reviewed paths", err)
	for _, suffix := range []string{"*/config/x", "*/config/*", "**/x", "a/config/*", "*/config/y"} {
		t.Run(suffix, func(t *testing.T) {
			budget := commandsurface.GlobBudget{Matches: 100, Visits: 100}
			got, err := commandsurface.MatchGlob(t.Context(), projectpaths.GlobFiles{Paths: paths}, parent+"/"+suffix, &budget)
			if suffix == "a/config/*" || suffix == "*/config/y" {
				var reject *toolrejection.ToolReject
				if !errors.As(err, &reject) || len(got) != 0 {
					t.Fatalf("expected a path refusal without matches, got %q, %v", got, err)
				}
				return
			}
			testutil.FailErr(t, "expand reviewed path", err)
			if !reflect.DeepEqual(got, []string{want}) {
				t.Fatalf("matched %q, want only %q", got, want)
			}
		})
	}
}

func TestGlobFilesSurfaceOperatingSystemRefusalOnlyWithoutMatches(t *testing.T) {
	tc, root := readSessionContext(t)
	for _, name := range []string{"locked", "open"} {
		dir := filepath.Join(root, name)
		testutil.FailErr(t, "create directory", os.Mkdir(dir, 0o755))
		testutil.FailErr(t, "write child", os.WriteFile(filepath.Join(dir, "x.txt"), nil, 0o600))
	}
	locked := filepath.Join(root, "locked")
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	testutil.FailErr(t, "deny listing", os.Chmod(locked, 0o311))
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "program paths", err)
	files := projectpaths.GlobFiles{Paths: paths}
	match := func(pattern string) ([]string, error) {
		return commandsurface.MatchGlob(t.Context(), files, pattern, &commandsurface.GlobBudget{Matches: 100, Visits: 100})
	}
	for _, pattern := range []string{"locked/*.txt", "*/*.other"} {
		got, err := match(pattern)
		reject := toolrejection.AsToolReject(err)
		if len(got) != 0 || !errors.Is(err, syscall.EACCES) || reject == nil || reject.Code != policycode.SystemPathUnavailable ||
			reject.Data["path"] != "locked" || reject.Data["system_refusal_kind"] != string(osrefusal.KindFilePermissions) || reject.Data["creation_required"] != false {
			t.Fatalf("%s matched %v with refusal %+v and error %v", pattern, got, reject, err)
		}
	}
	for _, pattern := range []string{"*/*.txt", "**/*.txt"} {
		got, err := match(pattern)
		testutil.FailErr(t, "match "+pattern, err)
		if !reflect.DeepEqual(got, []string{"open/x.txt"}) {
			t.Fatalf("%s matched %v", pattern, got)
		}
	}
}
