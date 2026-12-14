package navigationref

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

func contextLocation(path, job string) api.NavigationTarget {
	return api.NavigationTarget{ProjectID: "p", RootID: "r", WorkerID: job, Path: path, EntryKind: api.NavigationEntryKindFile}
}

func TestContextBindingKeepsObservedScope(t *testing.T) {
	p := &project.Project{ID: "p", Roots: []project.Root{{ID: "r", Path: "/unavailable", IsPrimary: true}}}
	context := &api.SourceContext{Locations: []api.NavigationTarget{
		contextLocation("src/a.go", "worker"), contextLocation(".ignored/LICENSE", ""),
	}}
	refs := BuildProjectPathReferences(p, "Updated a.go and `LICENSE`. Branch `main` passed contract/integration tests.", context, "")
	if len(refs) != 3 || refs[0].WorkerID != "worker" || refs[0].Path != "src/a.go" || refs[1].Path != ".ignored/LICENSE" || refs[2].Status != api.NavigationPending {
		t.Fatalf("refs=%+v", refs)
	}
	for _, ref := range refs {
		if ref.Explicit {
			t.Fatalf("inferred ref became authored: %+v", ref)
		}
	}
}

func TestContextAmbiguityAndOccurrences(t *testing.T) {
	p := &project.Project{ID: "p"}
	context := &api.SourceContext{Locations: []api.NavigationTarget{contextLocation("src/a.go", "one"), contextLocation("src/a.go", "two")}}
	refs := BuildProjectPathReferences(p, "`a.go` and a.go [a.go](source://r/src/a.go?job_id=one)", context, "")
	if len(refs) != 3 || refs[0].Status != api.NavigationAmbiguous || len(refs[0].Candidates) != 2 || refs[1].Syntax != "text" || refs[2].WorkerID != "one" || !refs[2].Explicit {
		t.Fatalf("refs=%+v", refs)
	}
	if refs[0].ID == refs[1].ID || refs[1].ID == refs[2].ID {
		t.Fatal("occurrence identities collided")
	}
}

func TestContextOverflowDoesNotGuess(t *testing.T) {
	p := &project.Project{ID: "p", Roots: []project.Root{{ID: "r", IsPrimary: true}}}
	context := &api.SourceContext{}
	for i := 0; i < 33; i++ {
		context.Locations = append(context.Locations, contextLocation(fmt.Sprintf("module%d/src/a.go", i), ""))
	}
	refs := BuildProjectPathReferences(p, "`src/a.go`", context, "")
	if len(refs) != 1 || refs[0].Status != api.NavigationUnavailable || refs[0].RootID != "" {
		t.Fatalf("ambiguous subset became exact: %+v", refs)
	}
	context.Truncated = true
	if got := BuildProjectPathReferences(p, "`a.go`", context, ""); len(got) != 0 {
		t.Fatalf("truncated context inferred uniqueness: %+v", got)
	}
}

func BenchmarkContextNavigation(b *testing.B) {
	for _, count := range []int{32, 512, 4096} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			p := &project.Project{ID: "p", Roots: []project.Root{{ID: "r", Path: "/unavailable", IsPrimary: true}}}
			context := &api.SourceContext{}
			var prose strings.Builder
			for i := 0; i < count; i++ {
				context.Locations = append(context.Locations, contextLocation(fmt.Sprintf("components/module%d/file%d.go", i, i), ""))
				if i < 128 {
					fmt.Fprintf(&prose, "Updated `file%d.go`.\n", i)
				}
			}
			content := prose.String()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				refs := BuildProjectPathReferences(p, content, context, "")
				if len(refs) != min(count, 128) {
					b.Fatalf("refs=%d", len(refs))
				}
			}
		})
	}
}

func BenchmarkVisibleLocationNavigation(b *testing.B) {
	for _, locations := range []int{4, 32, 128} {
		b.Run(fmt.Sprint(locations), func(b *testing.B) {
			p := &project.Project{ID: "p", Outside: project.Root{ID: "outside"}}
			visible := make([]VisibleLocation, 0, locations)
			for i := 0; i < locations; i++ {
				visible = append(visible, VisibleLocation{
					Anchor:   fmt.Sprintf("var/state/scratch/chat-%d", i),
					HideDirs: []string{".tmp"},
				})
			}
			var prose strings.Builder
			for i := 0; i < api.MaxMessageNavigationRefs; i++ {
				fmt.Fprintf(&prose, "See `/var/state/scratch/chat-%d/dir/file%d.yml`.\n", i%locations, i)
			}
			content := prose.String()
			opts := BuildOptions{VisibleLocations: visible}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				refs := BuildProjectPathReferences(p, content, nil, "", opts)
				if len(refs) != api.MaxMessageNavigationRefs {
					b.Fatalf("refs=%d", len(refs))
				}
			}
		})
	}
}

func TestOutsidePathsBindOnlyToTheSuppliedFileIdentity(t *testing.T) {
	p := &project.Project{ID: "p", Outside: project.Root{ID: "outside"}}
	location := api.NavigationTarget{
		ProjectID: "p", RootID: "outside", Path: "home/fixture/original.txt",
		EntryKind: api.NavigationEntryKindFile, FileID: "recorded-file",
	}
	context := &api.SourceContext{Locations: []api.NavigationTarget{location}}
	prose := "Updated `/home/fixture/original.txt` and [the file](source://outside/home/fixture/original.txt)."
	got := BuildProjectPathReferences(p, prose, nil, "")
	if len(got) != 1 || !got[0].Explicit || got[0].Status != api.NavigationUnavailable || got[0].Path != location.Path {
		t.Fatalf("unbound outside paths must drop inferred prose and keep authored link unavailable: %+v", got)
	}
	refs := BuildProjectPathReferences(p, prose, context, "")
	if len(refs) != 2 {
		t.Fatalf("outside references = %+v", refs)
	}
	for _, ref := range refs {
		if ref.FileID != location.FileID || ref.RootID != location.RootID || ref.Status != api.NavigationResolved {
			t.Fatalf("outside reference = %+v", ref)
		}
	}
}

func TestSessionAreaAddressesBindToOutsideLocations(t *testing.T) {
	p := &project.Project{
		ID:      "p",
		Roots:   []project.Root{{ID: "r", Label: "app", Path: "/repo", IsPrimary: true}},
		Outside: project.Root{ID: "outside"},
	}
	areas := projectroot.SessionAreas{
		Scratch: "/Users/cdbeckman/.config/paintedwolf-dev/scratch/u7jt4kczqq",
		Output:  "/Users/cdbeckman/.config/paintedwolf-dev/output/u7jt4kczqq",
	}
	dashTarget := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/cdbeckman/.config/paintedwolf-dev/scratch/u7jt4kczqq/dashboard.json",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-dash",
	}
	outTarget := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/cdbeckman/.config/paintedwolf-dev/output/u7jt4kczqq/prog.stdout",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-out",
	}
	dirTarget := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/cdbeckman/.config/paintedwolf-dev/scratch/u7jt4kczqq",
		EntryKind: api.NavigationEntryKindFolder,
	}
	ctx := &api.SourceContext{Locations: []api.NavigationTarget{dashTarget, outTarget, dirTarget}}

	// Incident reply with @scratch/dashboard.json, $scratch/dashboard.json, ${scratch}/dashboard.json,
	// @output/prog.stdout, $output/prog.stdout, and bare $scratch / @scratch.
	prose := "Inspect @scratch/dashboard.json, $scratch/dashboard.json, `${scratch}/dashboard.json`, @output/prog.stdout, `$output/prog.stdout`, and $scratch."
	refs := BuildProjectPathReferences(p, prose, ctx, "", BuildOptions{SessionAreas: areas})
	if len(refs) != 6 {
		t.Fatalf("got %d refs: %+v", len(refs), refs)
	}
	for i := 0; i < 3; i++ {
		if refs[i].Status != api.NavigationResolved || refs[i].RootID != "outside" || refs[i].FileID != "fid-dash" || refs[i].Path != dashTarget.Path {
			t.Fatalf("ref[%d] = %+v, want dashboard target", i, refs[i])
		}
	}
	for i := 3; i < 5; i++ {
		if refs[i].Status != api.NavigationResolved || refs[i].RootID != "outside" || refs[i].FileID != "fid-out" || refs[i].Path != outTarget.Path {
			t.Fatalf("ref[%d] = %+v, want output target", i, refs[i])
		}
	}
	if refs[5].Status != api.NavigationResolved || refs[5].RootID != "outside" || refs[5].EntryKind != api.NavigationEntryKindFolder || refs[5].Path != dirTarget.Path {
		t.Fatalf("ref[5] = %+v, want bare $scratch folder target", refs[5])
	}

	// Unbound @scratch/nope.txt, escape @scratch/../x, missing area, and arbitrary $HOME/foo produce no refs.
	if got := BuildProjectPathReferences(p, "See @scratch/nope.txt, $scratch/nope.txt, @scratch/../u7jt4kczqq/dashboard.json, and $HOME/foo.", ctx, "", BuildOptions{SessionAreas: areas}); len(got) != 0 {
		t.Fatalf("unexpected refs for invalid/unbound addresses: %+v", got)
	}
	if got := BuildProjectPathReferences(p, "See @scratch/dashboard.json and $scratch/dashboard.json.", ctx, "", BuildOptions{}); len(got) != 0 {
		t.Fatalf("missing session areas produced refs: %+v", got)
	}

	// Worker vs parent isolation: same relative name @scratch/x resolves to each owner's distinct file.
	workerAreas := projectroot.SessionAreas{Scratch: "/Users/cdbeckman/.config/paintedwolf-dev/scratch/worker-abc"}
	workerX := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/cdbeckman/.config/paintedwolf-dev/scratch/worker-abc/x",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-worker-x",
	}
	parentX := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/cdbeckman/.config/paintedwolf-dev/scratch/u7jt4kczqq/x",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-parent-x",
	}
	bothCtx := &api.SourceContext{Locations: []api.NavigationTarget{workerX, parentX}}
	workerRefs := BuildProjectPathReferences(p, "See @scratch/x and $scratch/x.", bothCtx, "", BuildOptions{SessionAreas: workerAreas})
	parentRefs := BuildProjectPathReferences(p, "See @scratch/x and $scratch/x.", bothCtx, "", BuildOptions{SessionAreas: areas})
	if len(workerRefs) != 2 || workerRefs[0].FileID != "fid-worker-x" || workerRefs[1].FileID != "fid-worker-x" {
		t.Fatalf("worker refs = %+v", workerRefs)
	}
	if len(parentRefs) != 2 || parentRefs[0].FileID != "fid-parent-x" || parentRefs[1].FileID != "fid-parent-x" {
		t.Fatalf("parent refs = %+v", parentRefs)
	}
}
