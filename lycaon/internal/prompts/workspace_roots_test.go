package prompts_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func renderRootsChanged(t *testing.T, before, after []projectroot.RootRef, active string) string {
	t.Helper()
	change := projectroot.DiffRoots(before, after)
	if change.Empty() {
		t.Fatal("fixture describes no root change")
	}
	reader, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
	testutil.FailErr(t, "DeclaredReader coordinator", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	out, err := engine.RenderKick(context.Background(), reader, "coordinator-roots-changed", prompts.RootsChangedKickData(change, after, active))
	testutil.FailErr(t, "render roots-changed notice", err)
	return out
}

func TestRootsChangedNoticeNamesEachChange(t *testing.T) {
	api := projectroot.RootRef{ID: "a", Label: "api", Variable: "api", Path: "/abs/api"}
	web := projectroot.RootRef{ID: "w", Label: "web", Variable: "web", Path: "/abs/web"}
	docs := projectroot.RootRef{ID: "d", Label: "docs", Variable: "docs", Path: "/abs/docs", IsPrimary: true}
	moved := docs
	moved.Path = "/abs/new-docs"
	renamed := web
	renamed.Label = "site"
	renamed.Variable = "site"
	renamedMoved := renamed
	renamedMoved.Path = "/abs/new-web"
	cases := []struct {
		name          string
		before, after []projectroot.RootRef
		want          []string
	}{
		{"added", []projectroot.RootRef{docs}, []projectroot.RootRef{docs, api}, []string{"Folders changed: added $api.", "  • $api"}},
		{"removed", []projectroot.RootRef{docs, web}, []projectroot.RootRef{docs}, []string{"Folders changed: removed $web."}},
		{"renamed", []projectroot.RootRef{docs, web}, []projectroot.RootRef{docs, renamed}, []string{"Folders changed: renamed $web → $site."}},
		{"moved and renamed", []projectroot.RootRef{docs, web}, []projectroot.RootRef{docs, renamedMoved}, []string{"Folders changed: renamed $web → $site."}},
		{"several", []projectroot.RootRef{docs, web}, []projectroot.RootRef{moved, api}, []string{"added $api; removed $web."}},
		{"last removed", []projectroot.RootRef{docs}, nil, []string{"removed $docs.", "No folder is attached now."}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := renderRootsChanged(t, c.before, c.after, "")
			for _, want := range c.want {
				if !strings.Contains(out, want) {
					t.Fatalf("notice missing %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "@") {
				t.Fatalf("notice must not contain @:\n%s", out)
			}
		})
	}
}

// A retired spelling is reported as unbound exactly when no current folder
// holds it, and only that host value closes the notice.
func TestRootsChangedNoticeMarksOnlyUnboundSpellings(t *testing.T) {
	docs := projectroot.RootRef{ID: "d", Label: "docs", Variable: "docs", Path: "/abs/docs", IsPrimary: true}
	web := projectroot.RootRef{ID: "w", Label: "web", Variable: "web", Path: "/abs/web"}
	site := web
	site.Label, site.Variable = "site", "site"
	reuse := projectroot.RootRef{ID: "n", Label: "web", Variable: "web", Path: "/abs/new-web"}
	for _, c := range []struct {
		name          string
		before, after []projectroot.RootRef
		unbound       string
	}{
		{"removed", []projectroot.RootRef{docs, web}, []projectroot.RootRef{docs}, "web"},
		{"renamed", []projectroot.RootRef{docs, web}, []projectroot.RootRef{docs, site}, "web"},
		{"renamed with spelling reused", []projectroot.RootRef{docs, web}, []projectroot.RootRef{docs, site, reuse}, ""},
		{"removed with spelling reused", []projectroot.RootRef{docs, web}, []projectroot.RootRef{docs, reuse}, ""},
		{"added", []projectroot.RootRef{docs}, []projectroot.RootRef{docs, web}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := prompts.RootsChangedKickData(projectroot.DiffRoots(c.before, c.after), c.after, "")
			var got []string
			for _, row := range data["changes"].([]map[string]any) {
				if v, _ := row["unbound_variable"].(string); v != "" {
					got = append(got, v)
				}
			}
			if want := []string{c.unbound}; (c.unbound == "" && len(got) != 0) || (c.unbound != "" && !slices.Equal(got, want)) {
				t.Fatalf("unbound spellings = %v, want %q", got, c.unbound)
			}
			out := strings.TrimSpace(renderRootsChanged(t, c.before, c.after, ""))
			closing := out[strings.LastIndex(out, "\n")+1:]
			if strings.Contains(closing, "$web ") != (c.unbound != "") {
				t.Fatalf("closing line %q disagrees with unbound %q", closing, c.unbound)
			}
		})
	}
}

// A host path move under an unchanged id and label is not model-visible: it
// is still recorded in history, but the kick data carries no row for it.
func TestRootsChangedMoveIsNotModelVisible(t *testing.T) {
	docs := projectroot.RootRef{ID: "d", Label: "docs", Path: "/abs/docs", IsPrimary: true}
	moved := docs
	moved.Path = "/abs/new-docs"
	change := projectroot.DiffRoots([]projectroot.RootRef{docs}, []projectroot.RootRef{moved})
	if change.Empty() {
		t.Fatal("path-only move must still be recorded in history")
	}
	if change.ModelVisible() {
		t.Fatal("path-only move must not be model-visible")
	}
	data := prompts.RootsChangedKickData(change, []projectroot.RootRef{moved}, "")
	if rows := data["changes"].([]map[string]any); len(rows) != 0 {
		t.Fatalf("move rows = %v", rows)
	}
}

func TestRootsChangedNoticeNamesNewPrimary(t *testing.T) {
	a := projectroot.RootRef{ID: "a", Label: "api", Variable: "api", Path: "/abs/api", IsPrimary: true}
	b := projectroot.RootRef{ID: "b", Label: "web", Variable: "web", Path: "/abs/web"}
	a2, b2 := a, b
	a2.IsPrimary, b2.IsPrimary = false, true
	out := renderRootsChanged(t, []projectroot.RootRef{a, b}, []projectroot.RootRef{a2, b2}, "")
	if !strings.Contains(out, "Folders changed: primary is now $web.") || !strings.Contains(out, "start in $web (session folder)") {
		t.Fatalf("primary notice = %q", out)
	}
}

func TestRootsChangedKickData_BoundsRows(t *testing.T) {
	roots := make([]projectroot.RootRef, pongoplain.MaxCollectionItems+1)
	for i := range roots {
		roots[i] = projectroot.RootRef{ID: fmt.Sprintf("root-%d", i), Label: fmt.Sprintf("root-%d", i), Path: fmt.Sprintf("/tmp/root-%d", i)}
	}
	data := prompts.RootsChangedKickData(projectroot.DiffRoots(nil, roots), roots, "")
	if after := data["after"].([]map[string]any); len(after) != pongoplain.MaxCollectionItems {
		t.Fatalf("after count = %d", len(after))
	}
	if changes := data["changes"].([]map[string]any); len(changes) != pongoplain.MaxCollectionItems || data["changes_omitted"].(int) != 1 {
		t.Fatalf("changes = %d omitted = %v", len(changes), data["changes_omitted"])
	}
	if got := data["after_omitted_count"].(int); got != 1 {
		t.Fatalf("after_omitted_count = %d", got)
	}
	// The bounded rows must also render within the template composition limits.
	renderRootsChanged(t, nil, roots, "")
}

func TestRootsChangedKickData_ReservesActiveRootBeyondCap(t *testing.T) {
	roots := make([]projectroot.RootRef, pongoplain.MaxCollectionItems+2)
	for i := range roots {
		roots[i] = projectroot.RootRef{
			ID:        fmt.Sprintf("root-%d", i),
			Label:     fmt.Sprintf("root-%d", i),
			Variable:  fmt.Sprintf("root_%d", i),
			Path:      fmt.Sprintf("/tmp/root-%d", i),
			IsPrimary: i == 0,
		}
	}
	active := roots[len(roots)-1]
	data := prompts.RootsChangedKickData(projectroot.DiffRoots(roots[:1], roots), roots, active.ID)
	after := data["after"].([]map[string]any)
	if len(after) != pongoplain.MaxCollectionItems {
		t.Fatalf("after count = %d want %d", len(after), pongoplain.MaxCollectionItems)
	}
	if got := data["after_omitted_count"].(int); got != 2 {
		t.Fatalf("after_omitted_count = %d want 2", got)
	}
	last := after[len(after)-1]
	if last["id"] != active.ID || last["is_active"] != true {
		t.Fatalf("last row = %+v want %s active", last, active.ID)
	}
	for i := range pongoplain.MaxCollectionItems - 1 {
		if after[i]["id"] != roots[i].ID || after[i]["is_active"] != false {
			t.Fatalf("after[%d] = %+v want %s inactive", i, after[i], roots[i].ID)
		}
	}
	if activeRoot, _ := data["active_root"].(map[string]any); activeRoot["id"] != active.ID {
		t.Fatalf("active_root = %+v want id %s", activeRoot, active.ID)
	}
}
