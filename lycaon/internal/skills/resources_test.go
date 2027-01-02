package skills

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/lycaon/lycaon/internal/testutil"
)

func writeResourceFiles(t *testing.T, dir string, n int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		testutil.FailErr(t, "mkdir", err)
	}
	for i := 0; i < n; i++ {
		name := "f" + pad3(i) + ".md"
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			testutil.FailErr(t, "write resource", err)
		}
	}
}

func TestDiscoverBundledResourcesListingBound(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("s"), 0o644); err != nil {
		testutil.FailErr(t, "write SKILL.md", err)
	}
	writeResourceFiles(t, filepath.Join(dir, "references"), ResourceListMax+5)

	resourceFS := os.DirFS(dir)
	catalog := DiscoverBundledResources(resourceFS, ".")
	if len(catalog.Visible) != ResourceListMax {
		t.Fatalf("listed=%d want %d", len(catalog.Visible), ResourceListMax)
	}
	if catalog.Omitted != 5 {
		t.Fatalf("omitted=%d want 5", catalog.Omitted)
	}
	for _, rel := range catalog.Visible {
		if rel == "SKILL.md" {
			t.Fatal("SKILL.md must not be listed as a resource")
		}
	}
	sk := Skill{Name: "bounded"}
	sk.BindResources(resourceFS, ".", catalog, dir)
	omittedRel := "references/f" + pad3(ResourceListMax) + ".md"
	if slices.Contains(catalog.Visible, omittedRel) {
		t.Fatalf("expected %q to be omitted from Visible", omittedRel)
	}
	body, err := sk.ReadResource(omittedRel)
	if err != nil || string(body) != "x" {
		t.Fatalf("ReadResource(%q) = %q, %v; want admitted omitted entry readable", omittedRel, body, err)
	}
	if gotPath := sk.SourcePath(omittedRel); gotPath != filepath.Join(dir, filepath.FromSlash(omittedRel)) {
		t.Fatalf("SourcePath(%q) = %q", omittedRel, gotPath)
	}
}

func TestDiscoverBundledResourcesWalkBound(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("s"), 0o644); err != nil {
		testutil.FailErr(t, "write SKILL.md", err)
	}
	total := ResourceWalkMax + 100
	writeResourceFiles(t, filepath.Join(dir, "assets"), total)

	resourceFS := os.DirFS(dir)
	catalog := DiscoverBundledResources(resourceFS, ".")
	if len(catalog.Visible) != ResourceListMax {
		t.Fatalf("listed=%d want %d", len(catalog.Visible), ResourceListMax)
	}
	if !catalog.Incomplete || catalog.Omitted != 0 {
		t.Fatalf("incomplete walk reported an exact count: %+v", catalog)
	}
	sk := Skill{Name: "walk-bounded"}
	sk.BindResources(resourceFS, ".", catalog, dir)
	omittedRel := "assets/f" + pad3(ResourceListMax) + ".md"
	if slices.Contains(catalog.Visible, omittedRel) {
		t.Fatalf("expected %q to be omitted from Visible", omittedRel)
	}
	if body, err := sk.ReadResource(omittedRel); err != nil || string(body) != "x" {
		t.Fatalf("ReadResource(%q) = %q, %v; want admitted omitted entry readable", omittedRel, body, err)
	}
}

func TestSkillReadResourceRejectsSymlinkSwapOutsideRoot(t *testing.T) {
	dir := t.TempDir()
	resource := filepath.Join(dir, "reference.md")
	if err := os.WriteFile(resource, []byte("inside"), 0o644); err != nil {
		testutil.FailErr(t, "write resource", err)
	}
	resourceFS := os.DirFS(dir)
	sk := Skill{Name: "safe"}
	sk.BindResources(resourceFS, ".", DiscoverBundledResources(resourceFS, "."), dir)
	body, err := sk.ReadResource("reference.md")
	if err != nil || string(body) != "inside" {
		t.Fatalf("initial read = %q, %v", body, err)
	}
	if err := os.Remove(resource); err != nil {
		testutil.FailErr(t, "remove resource", err)
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		testutil.FailErr(t, "write external resource", err)
	}
	if err := os.Symlink(outside, resource); err != nil {
		testutil.FailErr(t, "replace resource with symlink", err)
	}
	if _, err := sk.ReadResource("reference.md"); err == nil {
		t.Fatal("root-confined resource read followed a swapped external symlink")
	}
}

func TestSkillSourcePathUsesBoundResourceCatalog(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "mkdir refs", os.MkdirAll(filepath.Join(root, "refs"), 0o755))
	testutil.FailErr(t, "write guide", os.WriteFile(filepath.Join(root, "refs", "guide.md"), []byte("guide"), 0o644))
	sk := Skill{Dir: "/display-only"}
	if sk.SourcePath("") != "" {
		t.Fatal("display-only directory supplied a physical location")
	}
	sk.BindResources(HostDirFS(root), ".", DiscoverBundledResources(HostDirFS(root), "."), root)
	if sk.SourcePath("") != filepath.Join(root, "SKILL.md") || sk.SourcePath("refs/guide.md") != filepath.Join(root, "refs/guide.md") {
		t.Fatal("bound resource identity was lost")
	}
	for _, resource := range []string{"../outside", "unknown.md", "."} {
		if sk.SourcePath(resource) != "" {
			t.Fatalf("unadmitted resource %q supplied a location", resource)
		}
	}
}

func TestSkillReadResourceAndSourcePathBeyondWalkBound(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("s"), 0o644); err != nil {
		testutil.FailErr(t, "write SKILL.md", err)
	}
	assetsDir := filepath.Join(dir, "assets")
	writeResourceFiles(t, assetsDir, ResourceWalkMax+10)

	beyondRel := "assets/f" + pad3(ResourceWalkMax+5) + ".md"
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.md")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		testutil.FailErr(t, "write outside", err)
	}
	if err := os.Symlink(outside, filepath.Join(assetsDir, "z_link.md")); err != nil {
		testutil.FailErr(t, "write symlink", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(assetsDir, "z_linked_dir")); err != nil {
		testutil.FailErr(t, "write symlinked dir", err)
	}

	for _, tc := range []struct {
		name     string
		hostRoot string
		project  bool
	}{
		{name: "project-host-dir", hostRoot: dir, project: true},
		{name: "pack-host-dir-fs", hostRoot: "", project: false},
		{name: "pack-os-dir-fs", hostRoot: "", project: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resourceFS := HostDirFS(dir)
			if tc.name == "pack-os-dir-fs" {
				resourceFS = os.DirFS(dir)
			}
			catalog := DiscoverBundledResources(resourceFS, ".")
			sk := Skill{Name: "large-skill", Project: tc.project}
			sk.BindResources(resourceFS, ".", catalog, tc.hostRoot)

			body, err := sk.ReadResource(beyondRel)
			if err != nil || string(body) != "x" {
				t.Fatalf("ReadResource(%q) = %q, %v; want %q, nil", beyondRel, body, err, "x")
			}
			if tc.hostRoot != "" {
				if got := sk.SourcePath(beyondRel); got != filepath.Join(dir, filepath.FromSlash(beyondRel)) {
					t.Fatalf("SourcePath(%q) = %q, want %q", beyondRel, got, filepath.Join(dir, filepath.FromSlash(beyondRel)))
				}
			}
			if _, err := sk.ReadResource("assets/z_link.md"); err == nil {
				t.Fatal("ReadResource followed symlink file")
			}
			if got := sk.SourcePath("assets/z_link.md"); got != "" {
				t.Fatalf("SourcePath returned symlink file path %q", got)
			}
			if _, err := sk.ReadResource("assets/z_linked_dir/outside.md"); err == nil {
				t.Fatal("ReadResource traversed symlinked directory")
			}
			if got := sk.SourcePath("assets/z_linked_dir/outside.md"); got != "" {
				t.Fatalf("SourcePath returned symlinked directory path %q", got)
			}
			if _, err := sk.ReadResource("SKILL.md"); err == nil {
				t.Fatal("ReadResource allowed SKILL.md")
			}
			if got := sk.SourcePath("SKILL.md"); got != "" {
				t.Fatalf("SourcePath allowed SKILL.md: %q", got)
			}
		})
	}
}

func TestResourceNamesAndReferenceWalkFailures(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "write hidden resource", os.WriteFile(filepath.Join(root, ".guide"), []byte("hidden"), 0o600))
	files := HostDirFS(root)
	catalog := DiscoverBundledResources(files, ".")
	if catalog.Incomplete || len(catalog.Visible) != 1 || catalog.Visible[0] != ".guide" {
		t.Fatalf("catalog = %+v", catalog)
	}
	var sk Skill
	sk.BindResources(files, ".", catalog, "")
	body, err := sk.ReadResource(catalog.Visible[0])
	testutil.FailErr(t, "read advertised resource", err)
	if string(body) != "hidden" {
		t.Fatalf("resource = %q", body)
	}
	refs, err := sk.MarkdownResources()
	testutil.FailErr(t, "optional references", err)
	if len(refs) != 0 {
		t.Fatalf("unexpected references: %v", refs)
	}
	writeResourceFiles(t, filepath.Join(root, "assets"), ResourceWalkMax)
	writeResourceFiles(t, filepath.Join(root, "references"), 1)
	sk.BindResources(files, ".", DiscoverBundledResources(files, "."), "")
	refs, err = sk.MarkdownResources()
	testutil.FailErr(t, "validate beyond display limit", err)
	if len(refs) != 1 || refs[0] != "references/f000.md" {
		t.Fatalf("references past display bound: %v", refs)
	}
	testutil.FailErr(t, "move references", os.Rename(filepath.Join(root, "references"), filepath.Join(root, "moved")))
	testutil.FailErr(t, "link references", os.Symlink(root, filepath.Join(root, "references")))
	if _, err := sk.MarkdownResources(); err == nil {
		t.Fatal("unreadable references were treated as absent")
	}
}

type unreadableReferences struct{ fstest.MapFS }

func (files unreadableReferences) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == "references" {
		return nil, fs.ErrPermission
	}
	return files.MapFS.ReadDir(name)
}

func TestPartialResourceListingKeepsSiblingsButCannotValidateReferences(t *testing.T) {
	files := unreadableReferences{fstest.MapFS{
		"references/private.md": {Data: []byte("template")},
		"sibling.txt":           {Data: []byte("readable")},
	}}
	catalog := DiscoverBundledResources(files, ".")
	if !catalog.Incomplete || catalog.Omitted != 0 || len(catalog.Visible) != 1 || catalog.Visible[0] != "sibling.txt" {
		t.Fatalf("partial listing = %+v", catalog)
	}
	var skill Skill
	skill.BindResources(files, ".", catalog, "")
	body, err := skill.ReadResource("sibling.txt")
	testutil.FailErr(t, "read visible sibling", err)
	if string(body) != "readable" {
		t.Fatalf("sibling = %q", body)
	}
	if refs, err := skill.MarkdownResources(); !errors.Is(err, fs.ErrPermission) || len(refs) != 0 {
		t.Fatalf("reference validation = %v, %v", refs, err)
	}
}
