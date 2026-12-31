package project

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDraftWorkspaceDirRequiresProjectID(t *testing.T) {
	if _, err := DraftWorkspaceDir("  "); err == nil {
		t.Fatal("expected missing project id error")
	}
}

func TestScopeFromToolContextNoRootsUsesDraftScratch(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	ctx := context.Background()
	reg := newProjectRegistry(t)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "reg.Create failed", err)
	if p.Roots[0].Label != "Draft" {
		t.Fatalf("draft root label = %q want Draft", p.Roots[0].Label)
	}
	scope := ScopeFromToolContext(p.ID, "", RootRefsFrom(p), "")
	if !scope.HasRoots {
		t.Fatal("expected HasRoots=true for draft scratch workspace")
	}
	wantScratch := filepath.Join(configDir, "drafts", p.ID)
	if resolved, err := filepath.EvalSymlinks(wantScratch); err == nil {
		wantScratch = resolved
	}
	if scope.WorkspacePath != wantScratch {
		t.Fatalf("WorkspacePath = %q want %q", scope.WorkspacePath, wantScratch)
	}
	if scope.WorkspaceRootID != p.Roots[0].ID {
		t.Fatalf("WorkspaceRootID = %q want %q", scope.WorkspaceRootID, p.Roots[0].ID)
	}
	if scope.ProjectID != p.ID {
		t.Fatalf("ProjectID = %q want %q", scope.ProjectID, p.ID)
	}
}

func TestScopeFromToolContextPrimaryDefault(t *testing.T) {
	ctx := context.Background()
	reg := newProjectRegistry(t)
	dir := t.TempDir()
	p, err := reg.Create(ctx, CreateParams{Roots: []AttachRootParams{{Path: dir}}})
	testutil.FailErr(t, "reg.Create failed", err)
	scope := ScopeFromToolContext(p.ID, "", RootRefsFrom(p), "")
	if !scope.HasRoots {
		t.Fatal("expected HasRoots=true")
	}
	wantPath, _ := filepath.EvalSymlinks(dir)
	if scope.WorkspacePath != wantPath {
		t.Fatalf("WorkspacePath = %q want %q", scope.WorkspacePath, wantPath)
	}
	if scope.WorkspaceRootID == "" {
		t.Fatal("expected primary WorkspaceRootID")
	}
}

func TestScopeFromToolContextExplicitRoot(t *testing.T) {
	ctx := context.Background()
	reg := newProjectRegistry(t)
	primary := t.TempDir()
	secondary := t.TempDir()
	p, err := reg.Create(ctx, CreateParams{Roots: []AttachRootParams{{Path: primary}}})
	testutil.FailErr(t, "reg.Create failed", err)
	change, err := reg.AttachRoot(ctx, p.ID, AttachRootParams{Path: secondary})
	testutil.FailErr(t, "reg.AttachRoot failed", err)
	p = change.After
	var secondaryID string
	secondaryPath := secondary
	if resolved, err := filepath.EvalSymlinks(secondary); err == nil {
		secondaryPath = resolved
	}
	for _, r := range p.Roots {
		if r.Path == secondaryPath {
			secondaryID = r.ID
			break
		}
	}
	if secondaryID == "" {
		t.Fatal("secondary root id missing")
	}
	scope := ScopeFromToolContext(p.ID, secondaryID, RootRefsFrom(p), "")
	if scope.WorkspaceRootID != secondaryID {
		t.Fatalf("WorkspaceRootID = %q want %q", scope.WorkspaceRootID, secondaryID)
	}
	if scope.WorkspacePath != secondaryPath {
		t.Fatalf("WorkspacePath = %q want %q", scope.WorkspacePath, secondaryPath)
	}

	// Nil roots with blank path yields HasRoots=false; nonblank explicit path keeps its exact spelling.
	blankNoRoots := ScopeFromToolContext(" "+p.ID+" ", "", nil, "   ")
	if blankNoRoots.HasRoots || blankNoRoots.WorkspacePath != "" || blankNoRoots.WorkspaceRootID != "" || blankNoRoots.ProjectID != p.ID {
		t.Fatalf("nil roots + blank path = %+v", blankNoRoots)
	}
	const explicitRawPath = "  /explicit/raw/workspace  "
	explicitNoRoots := ScopeFromToolContext(p.ID, "", nil, explicitRawPath)
	if !explicitNoRoots.HasRoots || explicitNoRoots.WorkspacePath != explicitRawPath || explicitNoRoots.WorkspaceRootID != "" {
		t.Fatalf("nil roots + explicit path = %+v, want exact path %q", explicitNoRoots, explicitRawPath)
	}

	// Roots with a distinct explicit nonblank path retain that spelling while keeping the root ID.
	withExplicitAndID := ScopeFromToolContext(p.ID, secondaryID, RootRefsFrom(p), explicitRawPath)
	if !withExplicitAndID.HasRoots || withExplicitAndID.WorkspaceRootID != secondaryID || withExplicitAndID.WorkspacePath != explicitRawPath {
		t.Fatalf("roots + explicit path + rootID = %+v, want root=%q path=%q", withExplicitAndID, secondaryID, explicitRawPath)
	}
	withExplicitDefaultID := ScopeFromToolContext(p.ID, "", RootRefsFrom(p), explicitRawPath)
	if !withExplicitDefaultID.HasRoots || withExplicitDefaultID.WorkspaceRootID != p.Roots[0].ID || withExplicitDefaultID.WorkspacePath != explicitRawPath {
		t.Fatalf("roots + explicit path + blank rootID = %+v, want primary root=%q path=%q", withExplicitDefaultID, p.Roots[0].ID, explicitRawPath)
	}
}
