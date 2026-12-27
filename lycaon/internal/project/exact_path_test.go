package project

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestResolveExistingDirRefusesEdgeWhitespaceAndSamePathIsExact(t *testing.T) {
	parent := t.TempDir()
	plain := filepath.Join(parent, "work")
	spaced := filepath.Join(parent, "work ")
	leading := filepath.Join(parent, " work")
	symlinkToSpaced := filepath.Join(parent, "link-work")
	testutil.FailErr(t, "mkdir plain", os.MkdirAll(plain, 0o700))
	testutil.FailErr(t, "mkdir spaced", os.MkdirAll(spaced, 0o700))
	testutil.FailErr(t, "mkdir leading", os.MkdirAll(leading, 0o700))
	testutil.FailErr(t, "symlink spaced", os.Symlink(spaced, symlinkToSpaced))

	wantPlain, err := filepath.EvalSymlinks(plain)
	testutil.FailErr(t, "eval plain", err)
	wantSpaced, err := filepath.EvalSymlinks(spaced)
	testutil.FailErr(t, "eval spaced", err)

	gotPlain, err := ResolveExistingDir(plain)
	testutil.FailErr(t, "ResolveExistingDir plain", err)
	if gotPlain != wantPlain {
		t.Fatalf("ResolveExistingDir(%q) = %q, want %q", plain, gotPlain, wantPlain)
	}

	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{name: "trailing space", path: spaced, want: spaced},
		{name: "leading space", path: leading, want: leading},
		{name: "symlink to trailing space", path: symlinkToSpaced, want: wantSpaced},
	} {
		got, err := ResolveExistingDir(tc.path)
		if !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("ResolveExistingDir(%s: %q) = (%q, %v), want ErrInvalidPath", tc.name, tc.path, got, err)
		}
		if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "whitespace") {
			t.Fatalf("ResolveExistingDir(%s) error = %q, want folder %q and whitespace explanation", tc.name, err.Error(), tc.want)
		}
	}

	if SamePath(plain, spaced) {
		t.Fatalf("SamePath(%q, %q) = true, want false", plain, spaced)
	}
	if !SamePath(spaced, spaced) {
		t.Fatalf("SamePath(%q, %q) = false, want true", spaced, spaced)
	}
	if SamePath("", "") || SamePath("   ", "   ") || SamePath("", ".") {
		t.Fatalf("SamePath must refuse blank paths")
	}
	for _, blank := range []string{"", "   ", "\t\n"} {
		if _, err := ResolveExistingDir(blank); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("ResolveExistingDir(%q) err = %v, want ErrInvalidPath", blank, err)
		}
	}
}

func TestAttachAndLookupRefuseWhitespaceFolderAndCompareExact(t *testing.T) {
	reg := newProjectRegistry(t)
	ctx := t.Context()
	parent := t.TempDir()
	plain := filepath.Join(parent, "work")
	spaced := filepath.Join(parent, "work ")
	symlinkToSpaced := filepath.Join(parent, "link-work")
	testutil.FailErr(t, "mkdir plain", os.MkdirAll(plain, 0o700))
	testutil.FailErr(t, "mkdir spaced", os.MkdirAll(spaced, 0o700))
	testutil.FailErr(t, "symlink spaced", os.Symlink(spaced, symlinkToSpaced))

	wantPlain, err := filepath.EvalSymlinks(plain)
	testutil.FailErr(t, "eval plain", err)
	wantSpaced, err := filepath.EvalSymlinks(spaced)
	testutil.FailErr(t, "eval spaced", err)

	// Creating a project with a trailing-space folder or a symlink resolving to it must be refused
	// and never fall back to the sibling folder.
	if _, err := reg.Create(ctx, CreateParams{Roots: []AttachRootParams{{Path: spaced}}}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Create(%q) err = %v, want ErrInvalidPath", spaced, err)
	}
	if _, err := reg.Create(ctx, CreateParams{Roots: []AttachRootParams{{Path: symlinkToSpaced}}}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Create(%q) err = %v, want ErrInvalidPath", symlinkToSpaced, err)
	}
	all, err := reg.List(ctx)
	testutil.FailErr(t, "List after refused creates", err)
	if len(all) != 0 {
		t.Fatalf("List after refused creates = %d, want 0", len(all))
	}

	// Creating and attaching the sibling folder succeeds; attaching work  or symlink is refused.
	p, err := reg.Create(ctx, CreateParams{Roots: []AttachRootParams{{Path: plain}}})
	testutil.FailErr(t, "Create plain", err)
	if _, err := reg.AttachRoot(ctx, p.ID, AttachRootParams{Path: spaced}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("AttachRoot(%q) err = %v, want ErrInvalidPath", spaced, err)
	}
	if _, err := reg.AttachRoot(ctx, p.ID, AttachRootParams{Path: symlinkToSpaced}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("AttachRoot(%q) err = %v, want ErrInvalidPath", symlinkToSpaced, err)
	}
	gotProject, err := reg.Get(ctx, p.ID)
	testutil.FailErr(t, "Get plain project", err)
	if len(gotProject.Roots) != 1 || gotProject.Roots[0].Path != wantPlain {
		t.Fatalf("plain project roots = %+v, want [%q]", gotProject.Roots, wantPlain)
	}

	// Exact comparison helpers still distinguish work from work  without trimming.
	spacedProject := Project{
		ID:    "proj-spaced",
		Roots: []Root{{ID: "r1", Path: wantSpaced, Kind: RootKindAttached, IsPrimary: true}},
	}
	if paths := RootPaths(&spacedProject); len(paths) != 1 || paths[0] != wantSpaced {
		t.Fatalf("RootPaths = %q, want [%q]", paths, wantSpaced)
	}
	if !IsSingleRootForPath(&spacedProject, wantSpaced) || IsSingleRootForPath(&spacedProject, wantPlain) {
		t.Fatalf("IsSingleRootForPath did not distinguish %q from %q", wantSpaced, wantPlain)
	}
	onlySpaced := []Project{spacedProject}
	if got := FindAllByRootPath(onlySpaced, wantSpaced); len(got) != 1 || got[0].ID != spacedProject.ID {
		t.Fatalf("FindAllByRootPath(%q) = %+v, want [%s]", wantSpaced, got, spacedProject.ID)
	}
	if got := FindAllByRootPath(onlySpaced, wantPlain); len(got) != 0 {
		t.Fatalf("FindAllByRootPath(%q) = %+v, want empty", wantPlain, got)
	}
	if !HasPath(onlySpaced, wantSpaced) || HasPath(onlySpaced, wantPlain) || HasPath(onlySpaced, "   ") {
		t.Fatalf("HasPath did not distinguish %q from %q", wantSpaced, wantPlain)
	}
	if attached, err := HasFolder(onlySpaced, wantSpaced); err != nil || !attached {
		t.Fatalf("HasFolder(%q) = %t, %v; want true, nil", wantSpaced, attached, err)
	}
	if attached, err := HasFolder(onlySpaced, wantPlain); err != nil || attached {
		t.Fatalf("HasFolder(%q) = %t, %v; want false, nil", wantPlain, attached, err)
	}
	if attached, err := HasFolder(onlySpaced, "   "); err != nil || attached {
		t.Fatalf("HasFolder(blank) = %t, %v; want false, nil", attached, err)
	}
	keyPlain, err := attachmentKey(plain)
	testutil.FailErr(t, "attachmentKey plain", err)
	keySpaced, err := attachmentKey(spaced)
	testutil.FailErr(t, "attachmentKey spaced", err)
	if keyPlain == keySpaced {
		t.Fatalf("attachmentKey collapsed %q and %q to %q", plain, spaced, keyPlain)
	}
	if _, err := attachmentKey("   "); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("attachmentKey(blank) err = %v, want ErrInvalidPath", err)
	}
	if OverlayCacheKey([]string{plain}) == OverlayCacheKey([]string{spaced}) {
		t.Fatalf("OverlayCacheKey collapsed %q and %q", plain, spaced)
	}
	dataDir := t.TempDir()
	if PathKeyedHostDataDir(dataDir, plain) == PathKeyedHostDataDir(dataDir, spaced) {
		t.Fatalf("PathKeyedHostDataDir collapsed %q and %q", plain, spaced)
	}
	if got := PathKeyedHostDataDir(dataDir, "   "); got != "" {
		t.Fatalf("PathKeyedHostDataDir(blank) = %q, want empty", got)
	}
}
