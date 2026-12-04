package project_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFolderVariableDerivationAndAllocationFixture(t *testing.T) {
	t.Parallel()
	// Exact fixture order from acceptance-plan.md.
	type spec struct {
		label string
		want  string
	}
	cases := []spec{
		{label: "api", want: "api"},
		{label: "Grafana Dash", want: "grafana_dash"},
		{label: "payments-api", want: "payments_api"},
		{label: "2026 site", want: "_2026_site"},
		{label: "my.app", want: "my_app"},
		{label: "my_app_2", want: "my_app_2"},
		{label: "my-app", want: "my_app_3"}, // skips occupied my_app_2
		{label: "日本語", want: "folder"},
		{label: "scratch", want: "folder_scratch"},
		{label: "http_proxy", want: "folder_http_proxy"},
		{label: "git-tools", want: "folder_git_tools"},
		{label: "env", want: "folder_env"},
		{label: "path", want: "folder_path"},
		{label: "ld_cache", want: "folder_ld_cache"},
	}

	occupied := map[string]struct{}{}
	for _, tc := range cases {
		got := project.AllocateRootVariable(tc.label, occupied, nil)
		if got != tc.want {
			t.Fatalf("AllocateRootVariable(%q) = %q, want %q", tc.label, got, tc.want)
		}
		occupied[got] = struct{}{}
	}

	// Retired names are skipped.
	retired := map[string]struct{}{"my_app": {}}
	if got := project.AllocateRootVariable("my.app", map[string]struct{}{}, retired); got != "my_app_2" {
		t.Fatalf("AllocateRootVariable with retired my_app = %q, want my_app_2", got)
	}
}

func TestSQLRegistryAssignsStableVariablesAcrossReorderReopenAndDraft(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, err := db.Open(filepath.Join(t.TempDir(), "store.db"))
	testutil.FailErr(t, "open db", err)
	defer func() { _ = store.Close() }()

	reg := project.NewSQLRegistry(store)
	base := t.TempDir()
	mkDir := func(name string) string {
		p := filepath.Join(base, name)
		testutil.FailErr(t, "mkdir "+name, os.MkdirAll(p, 0o755))
		return p
	}

	// Attach in the acceptance-plan fixture order (skipping reserved label "scratch"
	// since NormalizeRootDisplayLabel rejects virtual root labels; test the other
	// reserved env names as real attached folders).
	specs := []struct {
		dir   string
		label string
		want  string
	}{
		{"d01", "api", "api"},
		{"d02", "Grafana Dash", "grafana_dash"},
		{"d03", "payments-api", "payments_api"},
		{"d04", "2026 site", "_2026_site"},
		{"d05", "my.app", "my_app"},
		{"d06", "my_app_2", "my_app_2"},
		{"d07", "my-app", "my_app_3"},
		{"d08", "日本語", "folder"},
		{"d09", "http_proxy", "folder_http_proxy"},
		{"d10", "git-tools", "folder_git_tools"},
		{"d11", "env", "folder_env"},
		{"d12", "path", "folder_path"},
		{"d13", "ld_cache", "folder_ld_cache"},
	}

	p, err := reg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: mkDir(specs[0].dir), Label: specs[0].label}},
	})
	testutil.FailErr(t, "create project", err)
	for _, s := range specs[1:] {
		_, err := reg.AttachRoot(ctx, p.ID, project.AttachRootParams{Path: mkDir(s.dir), Label: s.label})
		testutil.FailErr(t, "attach "+s.label, err)
	}

	loaded, err := reg.Get(ctx, p.ID)
	testutil.FailErr(t, "get project", err)
	byLabel := map[string]string{}
	byID := map[string]string{}
	var secondRootID, myDotAppID string
	for _, r := range loaded.Roots {
		byLabel[r.Label] = r.Variable
		byID[r.ID] = r.Variable
		if r.Label == "Grafana Dash" {
			secondRootID = r.ID
		}
		if r.Label == "my.app" {
			myDotAppID = r.ID
		}
	}
	for _, s := range specs {
		if got := byLabel[s.label]; got != s.want {
			t.Fatalf("root %q variable = %q, want %q", s.label, got, s.want)
		}
	}
	if loaded.Outside.Variable != "" {
		t.Fatalf("outside namespace variable = %q, want empty", loaded.Outside.Variable)
	}
	for _, ref := range loaded.SourceRoots() {
		if ref.Outside {
			t.Fatalf("SourceRoots() must not include outside namespace")
		}
		if ref.Variable != byID[ref.ID] {
			t.Fatalf("RootRef.Variable for %s = %q, want %q", ref.Label, ref.Variable, byID[ref.ID])
		}
	}

	// Reorder (switch primary) and reopen: no variable changes.
	isPrimary := true
	_, err = reg.PatchRoot(ctx, p.ID, secondRootID, project.PatchRootParams{IsPrimary: &isPrimary})
	testutil.FailErr(t, "switch primary", err)
	reloaded, err := reg.Get(ctx, p.ID)
	testutil.FailErr(t, "reload project", err)
	for _, r := range reloaded.Roots {
		if r.Variable != byID[r.ID] {
			t.Fatalf("reorder changed variable for %s: got %q want %q", r.Label, r.Variable, byID[r.ID])
		}
	}

	// Detach my.app: my-app keeps my_app_3.
	_, err = reg.DetachRoot(ctx, p.ID, myDotAppID)
	testutil.FailErr(t, "detach my.app", err)
	afterDetach, err := reg.Get(ctx, p.ID)
	testutil.FailErr(t, "get after detach", err)
	for _, r := range afterDetach.Roots {
		if r.Label == "my-app" && r.Variable != "my_app_3" {
			t.Fatalf("my-app variable changed after detach: got %q want my_app_3", r.Variable)
		}
	}

	// Draft project gets a variable; outside gets none.
	draftProj, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft project", err)
	if len(draftProj.Roots) != 1 || draftProj.Roots[0].Variable == "" {
		t.Fatalf("draft root = %+v, want non-empty variable", draftProj.Roots)
	}
	if draftProj.Outside.Variable != "" {
		t.Fatalf("draft outside variable = %q, want empty", draftProj.Outside.Variable)
	}
}
