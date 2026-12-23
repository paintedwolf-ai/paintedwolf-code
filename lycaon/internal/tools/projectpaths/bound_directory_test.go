//go:build darwin || linux

package projectpaths_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestAttachedAncestorKeepsNativeReadsAndWalksOutsideHostState(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", "")
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	facts := rootfacts.Install(t)
	registry := projecttest.NewRegistry(t)
	p, err := projecttest.CreateWithRoot(t.Context(), registry, facts.Work)
	testutil.FailErr(t, "create project", err)
	change, err := registry.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: facts.ContainsState, Label: "config"})
	testutil.FailErr(t, "attach ordinary state ancestor", err)
	tc := tools.ToolContext{Source: tools.InvocationSource{
		Roots: project.RootRefsFrom(change.After), ActiveRootID: change.Added.ID,
	}}
	protected := filepath.Join(facts.InsideState, "host-fixture")
	ordinary := filepath.Join(facts.ContainsState, "ordinary.txt")
	testutil.FailErr(t, "seed synthetic host fixture", os.WriteFile(protected, []byte("private fixture"), 0o600))
	testutil.FailErr(t, "seed ordinary sibling", os.WriteFile(ordinary, []byte("public fixture"), 0o600))
	resolved, err := projectpaths.ResolveRead(t.Context(), nil, tc, "ordinary.txt")
	testutil.FailErr(t, "resolve ordinary sibling", err)
	if resolved.Abs != ordinary {
		t.Fatalf("ordinary file resolved to %q", resolved.Abs)
	}
	rel, err := filepath.Rel(facts.ContainsState, protected)
	testutil.FailErr(t, "resolve fixture coordinates", err)
	wantControlPlane := func(err error) {
		t.Helper()
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.SandboxControlPlaneDenied {
			t.Fatalf("state path refusal = %v", err)
		}
	}
	for _, path := range []string{protected, rel, "@config/" + filepath.ToSlash(rel)} {
		_, err := projectpaths.ResolveRead(t.Context(), nil, tc, path)
		wantControlPlane(err)
		_, err = projectpaths.ResolveWrite(t.Context(), nil, tc, path)
		wantControlPlane(err)
	}
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "bind invocation", err)
	bound, err := paths.Bind(t.Context(), ".", false)
	testutil.FailErr(t, "bind attached directory", err)
	directory, err := bound.OpenDir()
	testutil.FailErr(t, "open attached directory", err)
	defer directory.Close()
	names, err := directory.Names(projectpaths.DirectoryNames{IncludeHidden: true})
	testutil.FailErr(t, "observe ordinary directory", err)
	if !slices.Contains(names, "ordinary.txt") {
		t.Fatalf("ordinary file is missing from the walk: %v", names)
	}
	child, err := directory.OpenChildDirectory(filepath.Base(facts.State))
	if child != nil {
		_ = child.Close()
		t.Fatal("recursive walk entered state")
	}
	wantControlPlane(err)
}

func TestHeldDirectoryReadsMembershipOnlyOnDemand(t *testing.T) {
	tc, root := readSessionContext(t)
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "bind invocation", err)
	bound, err := paths.Bind(t.Context(), ".", false)
	testutil.FailErr(t, "bind directory", err)
	shared, err := fseffect.OpenReadRoot(root)
	testutil.FailErr(t, "open shared root", err)
	defer func() { testutil.FailErr(t, "close shared root", shared.Close()) }()
	directory, err := bound.OpenDirWithRoot(shared)
	testutil.FailErr(t, "hold directory", err)
	testutil.FailErr(t, "create after opening", os.WriteFile(filepath.Join(root, "late"), []byte("late"), 0o600))
	_, stat, err := directory.StatChild("late")
	testutil.FailErr(t, "stat without listing", err)
	if stat.Size != 4 {
		t.Fatalf("held child=%+v", stat)
	}
	first, err := directory.Names(projectpaths.DirectoryNames{Maximum: 0, IncludeHidden: true})
	testutil.FailErr(t, "read names on demand", err)
	if !slices.Contains(first, "late") {
		t.Fatalf("opening consumed membership: %v", first)
	}
	testutil.FailErr(t, "create after listing", os.WriteFile(filepath.Join(root, "later"), []byte("later"), 0o600))
	second, err := directory.Names(projectpaths.DirectoryNames{Maximum: 0, IncludeHidden: true})
	testutil.FailErr(t, "reuse held membership", err)
	if !slices.Equal(first, second) || slices.Contains(second, "later") {
		t.Fatalf("held membership changed: %v -> %v", first, second)
	}
	testutil.FailErr(t, "close directory", directory.Close())
	file, err := shared.OpenExact("late")
	testutil.FailErr(t, "shared root survives directory", err)
	testutil.FailErr(t, "close retained file", file.Close())
}

func TestHeldDirectoryBoundsOnlyVisibleNames(t *testing.T) {
	tc, root := readSessionContext(t)
	testutil.FailErr(t, "create recovery tree", os.MkdirAll(filepath.Join(root, ".paintedwolf", "recovery"), 0o700))
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "bind invocation", err)
	bound, err := paths.Bind(t.Context(), ".", false)
	testutil.FailErr(t, "bind directory", err)
	directory, err := bound.OpenDir()
	testutil.FailErr(t, "open bounded directory", err)
	defer func() { testutil.FailErr(t, "close bounded directory", directory.Close()) }()
	names, err := directory.Names(projectpaths.DirectoryNames{Maximum: 1, IncludeHidden: true})
	var exceeded *projectpaths.DirectoryEntriesLimitError
	if !errors.As(err, &exceeded) || exceeded.Entries != 2 || len(names) != 0 {
		t.Fatalf("bounded names=%v error=%v", names, err)
	}
	if _, err := directory.Names(projectpaths.DirectoryNames{Maximum: 0, IncludeHidden: true}); !errors.As(err, &exceeded) {
		t.Fatalf("partial listing became complete: %v", err)
	}
}

func TestClosedDirectoryCannotPublishAnEmptyNamespace(t *testing.T) {
	tc, _ := readSessionContext(t)
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "bind invocation", err)
	bound, err := paths.Bind(t.Context(), ".", false)
	testutil.FailErr(t, "bind directory", err)
	directory, err := bound.OpenDir()
	testutil.FailErr(t, "hold directory", err)
	testutil.FailErr(t, "close directory", directory.Close())
	var first error
	for range 2 {
		names, err := directory.Names(projectpaths.DirectoryNames{Maximum: 0, IncludeHidden: true})
		if err == nil || len(names) != 0 {
			t.Fatalf("closed namespace=%v error=%v", names, err)
		}
		if first != nil && !errors.Is(err, first) {
			t.Fatal("closed directory discarded its failed observation")
		}
		first = err
	}
}
