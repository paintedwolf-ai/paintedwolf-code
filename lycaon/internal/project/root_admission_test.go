package project_test

import (
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
)

func TestRootAdmissionFollowsTheStandingWriteRootCheck(t *testing.T) {
	facts := rootfacts.Install(t)
	if admitted, code := (project.Root{Path: facts.Work}).Admission(); !admitted || code != "" {
		t.Fatalf("work folder admission = (%v, %q), want admitted", admitted, code)
	}
	for _, root := range facts.EditorOnly() {
		admitted, code := (project.Root{Path: root.Path}).Admission()
		if admitted || code != root.Code {
			t.Errorf("%s admission = (%v, %q), want (false, %q)", root.Name, admitted, code, root.Code)
		}
	}
}

func TestAgentReadingsHoldAdmittedRootsOnly(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", "")
	facts := rootfacts.Install(t)
	primary := true
	params := project.CreateParams{Roots: []project.AttachRootParams{{Path: facts.Work}}}
	for _, root := range facts.EditorOnly() {
		params.Roots = append(params.Roots, project.AttachRootParams{Path: root.Path})
	}
	registry := projecttest.NewRegistry(t)
	p, err := registry.Create(t.Context(), params)
	testutil.FailErr(t, "create project", err)
	change, err := registry.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: facts.Home, IsPrimary: &primary})
	testutil.FailErr(t, "attach home ancestor", err)
	p = change.After
	home := rootByPath(t, p, facts.Home)
	work := rootByPath(t, p, facts.Work)

	refs := project.RootRefsFrom(p)
	if len(refs) != 2 || refs[0].ID != home.ID || !refs[0].IsPrimary || refs[1].ID != work.ID {
		t.Fatalf("RootRefsFrom = %+v, want home as primary followed by work", refs)
	}
	if got := project.RootPaths(p); !slices.Equal(got, []string{facts.Home, facts.Work}) {
		t.Fatalf("RootPaths = %v, want [%s, %s]", got, facts.Home, facts.Work)
	}
	if got := project.PrimaryRootPath(p); got != facts.Home {
		t.Fatalf("PrimaryRootPath = %q, want the attached home root", got)
	}
	if got := project.AttachedPrimaryPath(p); got != facts.Home {
		t.Fatalf("AttachedPrimaryPath = %q, want the attached primary", got)
	}
	if id, path, err := project.ResolveWorkspaceRoot(p, ""); err != nil || id != home.ID || path != facts.Home {
		t.Fatalf("ResolveWorkspaceRoot(\"\") = (%q, %q, %v), want the home root", id, path, err)
	}
	state := rootByPath(t, p, facts.InsideState)
	if _, _, err := project.ResolveWorkspaceRoot(p, state.ID); !errors.Is(err, project.ErrNotFound) {
		t.Fatalf("ResolveWorkspaceRoot(editor-only) err = %v, want ErrNotFound", err)
	}

	source := p.SourceRoots()
	if len(source) != len(p.Roots) || source[0].ID != home.ID || !source[0].IsPrimary {
		t.Fatalf("SourceRoots = %+v, want every root with the attached primary first", source)
	}
	if got, want := p.WorkspaceID(), sourceworkspace.ID(p.ID, source); got != want {
		t.Fatalf("WorkspaceID = %q, want the identity of every attached root %q", got, want)
	}
}

func TestProjectWireStatesAdmission(t *testing.T) {
	facts := rootfacts.Install(t)
	params := project.CreateParams{Roots: []project.AttachRootParams{{Path: facts.Work}}}
	for _, root := range facts.EditorOnly() {
		params.Roots = append(params.Roots, project.AttachRootParams{Path: root.Path})
	}
	p, err := projecttest.NewRegistry(t).Create(t.Context(), params)
	testutil.FailErr(t, "create project", err)
	want := map[string]string{facts.Work: ""}
	for _, root := range facts.EditorOnly() {
		want[root.Path] = root.Code
	}
	for _, root := range project.ToAPI(p).Roots {
		code, ok := want[root.Path]
		if !ok {
			t.Fatalf("unexpected wire root %q", root.Path)
		}
		switch {
		case code == "" && (!root.Admitted || root.AdmissionCode != nil):
			t.Errorf("%s: admitted=%v code=%v, want admitted with no code", root.Path, root.Admitted, root.AdmissionCode)
		case code != "" && (root.Admitted || root.AdmissionCode == nil || *root.AdmissionCode != code):
			t.Errorf("%s: admitted=%v code=%v, want editor-only with %q", root.Path, root.Admitted, root.AdmissionCode, code)
		}
	}
}

func TestAllAdmittedProjectReadingsAgree(t *testing.T) {
	facts := rootfacts.Install(t)
	other := facts.Work + "-other"
	testutil.FailErr(t, "mkdir", os.MkdirAll(other, 0o700))
	p, err := projecttest.NewRegistry(t).Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{{Path: facts.Work}, {Path: other}}})
	testutil.FailErr(t, "create project", err)
	if !slices.Equal(project.RootRefsFrom(p), p.SourceRoots()) {
		t.Fatalf("RootRefsFrom = %+v, SourceRoots = %+v; an all-admitted project must read the same", project.RootRefsFrom(p), p.SourceRoots())
	}
	if project.PrimaryRootPath(p) != project.AttachedPrimaryPath(p) {
		t.Fatal("primary paths differ for an all-admitted project")
	}
}

func rootByPath(t *testing.T, p *project.Project, path string) projectroot.RootRef {
	t.Helper()
	for _, root := range p.SourceRoots() {
		if root.Path == path {
			return root
		}
	}
	t.Fatalf("no root at %s", path)
	return projectroot.RootRef{}
}
