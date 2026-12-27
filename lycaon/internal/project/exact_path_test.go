package project

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestResolveExistingDirAndSamePathPreserveTrailingSpaces(t *testing.T) {
	parent := t.TempDir()
	plain := filepath.Join(parent, "work")
	spaced := filepath.Join(parent, "work ")
	testutil.FailErr(t, "mkdir plain", os.MkdirAll(plain, 0o700))
	testutil.FailErr(t, "mkdir spaced", os.MkdirAll(spaced, 0o700))

	gotPlain, err := ResolveExistingDir(plain)
	testutil.FailErr(t, "ResolveExistingDir plain", err)
	gotSpaced, err := ResolveExistingDir(spaced)
	testutil.FailErr(t, "ResolveExistingDir spaced", err)

	wantPlain, err := filepath.EvalSymlinks(plain)
	testutil.FailErr(t, "eval plain", err)
	wantSpaced, err := filepath.EvalSymlinks(spaced)
	testutil.FailErr(t, "eval spaced", err)

	if gotPlain != wantPlain {
		t.Fatalf("ResolveExistingDir(%q) = %q, want %q", plain, gotPlain, wantPlain)
	}
	if gotSpaced != wantSpaced {
		t.Fatalf("ResolveExistingDir(%q) = %q, want %q", spaced, gotSpaced, wantSpaced)
	}
	if gotPlain == gotSpaced {
		t.Fatalf("ResolveExistingDir collapsed %q and %q to %q", plain, spaced, gotPlain)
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

func TestAttachAndLookupPreserveTrailingSpaceFolder(t *testing.T) {
	reg := newProjectRegistry(t)
	ctx := t.Context()
	parent := t.TempDir()
	plain := filepath.Join(parent, "work")
	spaced := filepath.Join(parent, "work ")
	testutil.FailErr(t, "mkdir plain", os.MkdirAll(plain, 0o700))
	testutil.FailErr(t, "mkdir spaced", os.MkdirAll(spaced, 0o700))

	wantPlain, err := filepath.EvalSymlinks(plain)
	testutil.FailErr(t, "eval plain", err)
	wantSpaced, err := filepath.EvalSymlinks(spaced)
	testutil.FailErr(t, "eval spaced", err)

	p, err := reg.Create(ctx, CreateParams{Roots: []AttachRootParams{{Path: spaced}}})
	testutil.FailErr(t, "Create with trailing-space folder", err)
	if len(p.Roots) != 1 || p.Roots[0].Path != wantSpaced {
		t.Fatalf("created root = %+v, want %q", p.Roots, wantSpaced)
	}
	if paths := RootPaths(p); len(paths) != 1 || paths[0] != wantSpaced {
		t.Fatalf("RootPaths = %q, want [%q]", paths, wantSpaced)
	}
	if !IsSingleRootForPath(p, wantSpaced) || IsSingleRootForPath(p, wantPlain) {
		t.Fatalf("IsSingleRootForPath did not distinguish %q from %q", wantSpaced, wantPlain)
	}
	all, err := reg.List(ctx)
	testutil.FailErr(t, "List", err)
	if got := FindAllByRootPath(all, wantSpaced); len(got) != 1 || got[0].ID != p.ID {
		t.Fatalf("FindAllByRootPath(%q) = %+v, want [%s]", wantSpaced, got, p.ID)
	}
	if got := FindAllByRootPath(all, wantPlain); len(got) != 0 {
		t.Fatalf("FindAllByRootPath(%q) = %+v, want empty", wantPlain, got)
	}
	lookup := ScopeLookup{Registry: reg}
	if id, resolved, known, err := lookup.ResolveProject(ctx, spaced); err != nil || !known || id != p.ID || resolved != wantSpaced {
		t.Fatalf("ScopeLookup(%q) = (%q, %q, %t, %v), want (%q, %q, true, nil)", spaced, id, resolved, known, err, p.ID, wantSpaced)
	}
	if _, _, known, err := lookup.ResolveProject(ctx, plain); err != nil || known {
		t.Fatalf("ScopeLookup(%q) = known=%t err=%v, want false, nil", plain, known, err)
	}

	// Attaching the sibling folder without a trailing space must succeed as a distinct root.
	change, err := reg.AttachRoot(ctx, p.ID, AttachRootParams{Path: plain})
	testutil.FailErr(t, "AttachRoot plain sibling", err)
	if len(change.After.Roots) != 2 {
		t.Fatalf("roots after attaching sibling = %d, want 2", len(change.After.Roots))
	}
	if change.Added == nil || change.Added.Path != wantPlain {
		t.Fatalf("added root = %+v, want %q", change.Added, wantPlain)
	}

	// Detaching work must leave work attached without colliding in HasPath,
	// HasFolder, attachmentKey, OverlayCacheKey, or PathKeyedHostDataDir.
	onlySpaced := []Project{*p}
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
