package linuxsandbox

import (
	"path/filepath"
	"testing"
)

func TestCreationFloorsHoldProtectedLocationsByName(t *testing.T) {
	t.Parallel()
	f := newCreationFloors(Filesystem{
		WriteRoots:    []string{"/p", "/p/.paintedwolf/rules/granted"},
		WriteFiles:    []string{"/p/sub/AGENTS.md"},
		ReadOnly:      []string{"/p/.paintedwolf/mcp.yaml", "/p/.paintedwolf/rules", "/p/.agents/skills"},
		Hidden:        []string{"/p/.secrets"},
		Restored:      []string{"/p/.paintedwolf/rules/granted"},
		ReadOnlyNames: []NamedFloor{{Below: "/p", Name: "AGENTS.md"}},
	})
	for _, tc := range []struct {
		kind creation
		path string
		want bool
	}{
		{createEntry, "/p/.paintedwolf/mcp.yaml", true},
		{createEntry, "/p/.PaintedWolf/MCP.yaml", true},
		{createEntry, "/p/.paintedwolf/notes.txt", false},
		{createDirectory, "/p/.paintedwolf", false},
		{createDirectory, "/p/.paintedwolf/rules", false},
		{createEntry, "/p/.paintedwolf/rules/x.yaml", true},
		{createEntry, "/p/.paintedwolf/rules/granted/x.yaml", false},
		{createDirectory, "/p/.agents/skills", true},
		{createEntry, "/p/.agents/skills/s/SKILL.md", true},
		{createEntry, "/p/.secrets", true},
		{createEntry, "/p/AGENTS.md", true},
		{createEntry, "/p/deep/er/agents.MD", true},
		{createEntry, "/p/sub/AGENTS.md", false},
		{createEntry, "/elsewhere/AGENTS.md", false},
		{createEntry, "/p/src/main.go", false},
		{createEntry, "/p/new-top-level", false},
		{renameSource, "/p/.paintedwolf", false},
		{renameSource, "/p/.paintedwolf/mcp.yaml", true},
		{renameSource, "/p/doc/AGENTS.md", true},
		{renameTarget, "/p/.paintedwolf", true},
		{renameTarget, "/p/.agents", true},
		{renameTarget, "/p", true},
		{renameTarget, "/p/src2", false},
		{renameTarget, "/p/x/AGENTS.md", true},
	} {
		if got := f.refuses(tc.kind, tc.path); got != tc.want {
			t.Errorf("refuses(%d, %q) = %v, want %v", tc.kind, tc.path, got, tc.want)
		}
	}
}

// A rule holds the files its pattern names, those that do not exist yet
// included, and leaves everything beside them writable.
func TestCreationFloorsHoldRuledFiles(t *testing.T) {
	t.Parallel()
	f := newCreationFloors(Filesystem{
		WriteRoots: []string{"/p"}, WriteFiles: []string{"/p/ask/open.txt", "/p/no/open.txt"},
		RuledFiles: []RuledFiles{
			{Below: "/p", Glob: "**/*.gen.ts", Except: []string{"/p/.git"}},
			{Below: "/p", Glob: "no/**"},
			{Below: "/p", Glob: "ask/*.txt", Reviewed: true},
		},
	})
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/p/a.gen.ts", true}, {"/p/src/a.gen.ts", true}, {"/p/src/a.ts", false}, {"/p/.git/a.gen.ts", false}, {"/q/a.gen.ts", false},
		{"/p/no/new", true}, {"/p/no/open.txt", true}, {"/p/no", false},
		{"/p/ask/a.txt", true}, {"/p/ask/open.txt", false}, {"/p/ask/a.md", false},
	} {
		for _, kind := range []creation{createEntry, renameSource, renameTarget} {
			if got := f.refuses(kind, tc.path); got != tc.want {
				t.Errorf("refuses(%d, %q) = %v, want %v", kind, tc.path, got, tc.want)
			}
		}
		if tc.want && !f.mayRefuseCreate(filepath.Base(tc.path)) {
			t.Errorf("%q takes the path that decides nothing", tc.path)
		}
	}
}

func TestAtOrUnderFoldComparesWholeComponents(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path, root string
		want       bool
	}{
		{"/a/b", "/a", true},
		{"/A/b", "/a", true},
		{"/ab", "/a", false},
		{"/a", "/a/b", false},
		{"/x", "/", true},
		{"/a/b/", "/a/b", true},
	} {
		if got := atOrUnderFold(tc.path, tc.root); got != tc.want {
			t.Errorf("atOrUnderFold(%q, %q) = %v, want %v", tc.path, tc.root, got, tc.want)
		}
	}
}

func TestCreationFloorsHoldPinnedDirectoryEntriesWithoutHoldingTheirChildren(t *testing.T) {
	t.Parallel()
	f := newCreationFloors(Filesystem{
		WriteRoots:      []string{"/home/person"},
		PinnedAncestors: []string{"/home/person", "/home/person/.config"},
	})
	if !f.mayRefuseCreate(".config") {
		t.Fatal("single-component unlink must take the path decision")
	}
	for _, tc := range []struct {
		path        string
		destination bool
		want        string
	}{
		{"/home/person/.config", false, "/home/person/.config"},
		{"/home/person/.config", true, "/home/person/.config"},
		{"/home/person", false, "/home/person"},
		{"/home", true, "/home/person"},
		{"/home/person/.config/other-app", true, ""},
		{"/home/person/.config-other", false, ""},
	} {
		if got := f.pinnedAncestorForMove(tc.path, tc.destination); got != tc.want {
			t.Errorf("pin for %q (destination=%t) = %q, want %q", tc.path, tc.destination, got, tc.want)
		}
	}
	if f.refuses(createDirectory, "/home/person/.config/other-app") {
		t.Fatal("ordinary descendants must stay writable")
	}
}
