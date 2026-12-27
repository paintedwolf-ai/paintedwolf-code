package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func writeDoc(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

// Docs anchor a paragraph that is not its own heading with an HTML anchor, and
// other docs link to it. Both spellings have to register.
func TestFileAnchorsAcceptsHeadingsAndHTMLAnchors(t *testing.T) {
	dir := t.TempDir()
	path := writeDoc(t, dir, "sample.md", `# Title

## Detection packs

<a id="overlay-not-floor"></a>
**Overlay, not floor.** Prose that carries its own anchor.

<a name="legacy-spelling"></a>

`+"```"+`
<a id="inside-a-fence"></a>
## Heading inside a fence
`+"```"+`
`)

	got := fileAnchors(path)

	for _, want := range []string{"title", "detection-packs", "overlay-not-floor", "legacy-spelling"} {
		if !got[want] {
			t.Errorf("anchor %q not registered; have %v", want, got)
		}
	}
	for _, absent := range []string{"inside-a-fence", "heading-inside-a-fence"} {
		if got[absent] {
			t.Errorf("anchor %q inside a fence must not register", absent)
		}
	}
}

// A link to an anchor the target does not declare fails the check.
func TestCheckFileReportsAMissingAnchor(t *testing.T) {
	dir := t.TempDir()
	target := writeDoc(t, dir, "target.md", "# Real heading\n\n<a id=\"real-anchor\"></a>\nBody.\n")
	source := writeDoc(t, dir, "source.md", `# Source

[good heading](target.md#real-heading)
[good anchor](target.md#real-anchor)
[bad](target.md#no-such-anchor)
`)

	anchors := map[string]map[string]bool{
		target: fileAnchors(target),
		source: fileAnchors(source),
	}
	problems := checkFile(source, "", anchors)

	if len(problems) != 1 {
		t.Fatalf("want exactly the one bad anchor, got %v", problems)
	}
	if !filepath.IsAbs(target) {
		t.Fatalf("test setup expects absolute paths, got %q", target)
	}
}

// Links into docs/ from agent policy, READMEs under scripts/, and shipped
// config are checked; their links elsewhere are not.
func TestRunChecksLinksIntoDocsFromCitingFiles(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{
		"docs/page.md":                    "# Page\n\n## Kept\n",
		"docs/names.md":                   "`scripts/tool/` `lycaon/AGENTS.md:1` `scripts/*.go` `lycaon/config/<id>.md` `other/gone.go`\n`lycaon/gone.go` and `scripts/gone/`\n",
		"AGENTS.md":                       "[ok](docs/page.md#kept) [gone](docs/page.md#removed) [elsewhere](missing.md)\n",
		"lycaon/AGENTS.md":                "[ok](../docs/page.md)\n",
		"lycaon-den/AGENTS.md":            "[moved](../docs/moved.md)\n",
		"README.md":                       "[self](#nowhere)\n",
		"scripts/tool/README.md":          "[gone](../../docs/gone.md)\n",
		"scripts/tool/notes.md":           "[not a readme](../../docs/gone.md)\n",
		"scripts/.venv/pkg/README.md":     "[hidden](../../../docs/gone.md)\n",
		"lycaon/config/packs/p/SKILL.md":  "[anchor](../../../../docs/page.md#missing)\n",
		"lycaon/config/packs/p/README.md": "[ok](../../../../docs/page.md#page)\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		testutil.FailErr(t, "create directory", os.MkdirAll(filepath.Dir(path), 0o755))
		writeDoc(t, filepath.Dir(path), filepath.Base(path), body)
	}

	var out strings.Builder
	if code := run(root, &out); code != 1 {
		t.Fatalf("run = %d, want 1; output:\n%s", code, out.String())
	}
	for _, want := range []string{
		"AGENTS.md:1: no heading for anchor: docs/page.md#removed",
		"lycaon-den/AGENTS.md:1: target does not exist: ../docs/moved.md",
		"scripts/tool/README.md:1: target does not exist: ../../docs/gone.md",
		"SKILL.md:1: no heading for anchor: ../../../../docs/page.md#missing",
		"docs/names.md:2: named file does not exist: lycaon/gone.go",
		"docs/names.md:2: named file does not exist: scripts/gone/",
		"doc-link-check: 6 broken link(s)",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	testutil.FailErr(t, "remove lycaon/AGENTS.md", os.Remove(filepath.Join(root, "lycaon", "AGENTS.md")))
	if code := run(root, &out); code != 2 {
		t.Fatalf("run without lycaon/AGENTS.md = %d, want 2", code)
	}
}

func TestRunPassesWhenEveryLinkResolves(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"docs", "lycaon-den", "lycaon/config", "scripts"} {
		testutil.FailErr(t, "create directory", os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	writeDoc(t, filepath.Join(root, "docs"), "page.md", "# Page\n\n[self](#page)\n")
	for _, name := range []string{"AGENTS.md", "README.md"} {
		writeDoc(t, root, name, "[page](docs/page.md#page)\n")
	}
	for _, dir := range []string{"lycaon", "lycaon-den"} {
		writeDoc(t, filepath.Join(root, dir), "AGENTS.md", "[page](../docs/page.md)\n")
	}
	var out strings.Builder
	if code := run(root, &out); code != 0 {
		t.Fatalf("run = %d, want 0; output:\n%s", code, out.String())
	}
}
