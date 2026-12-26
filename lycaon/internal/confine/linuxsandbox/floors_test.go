package linuxsandbox

import "testing"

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
		{placeEntry, "/p/.paintedwolf", true},
		{placeEntry, "/p/.agents", true},
		{placeEntry, "/p", true},
		{placeEntry, "/p/src2", false},
		{placeEntry, "/p/x/AGENTS.md", true},
	} {
		if got := f.refuses(tc.kind, tc.path); got != tc.want {
			t.Errorf("refuses(%d, %q) = %v, want %v", tc.kind, tc.path, got, tc.want)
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
		{"/a/\u017fkills/x", "/a/skills", true},
		{"/a/skills/x", "/a/\u017fkills", true},
		{"/a/skill", "/a/skills", false},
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

func TestFilesystemHidesReadPaths(t *testing.T) {
	t.Parallel()
	fs := Filesystem{
		Hidden:     []string{"/home/user/.aws", "/proj/.secret"},
		Restored:   []string{"/home/user/.aws/public"},
		WriteRoots: []string{"/proj", "/home/user/.aws/work"},
	}
	f := newCreationFloors(fs)
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/home/user/.aws", true},
		{"/home/user/.aws/credentials", true},
		{"/home/user/.AWS/sub (deleted)", true},
		{"/home/user/.aws/public", false},
		{"/home/user/.aws/public/file", false},
		{"/home/user/.aws/work/file", false},
		{"/proj/.secret", true},
		{"/proj/.secret/key", true},
		{"/proj/src", false},
		{"/home/user", false},
		{"pipe:[12345]", false},
	} {
		if got := fs.hidesReadPath(tc.path); got != tc.want {
			t.Errorf("Filesystem.hidesReadPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
		if got := f.hidesReadPath(tc.path); got != tc.want {
			t.Errorf("creationFloors.hidesReadPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestCreationFloorsIgnoreNonAbsolutePaths(t *testing.T) {
	t.Parallel()
	f := newCreationFloors(Filesystem{
		ReadOnly: []string{"relative/held", "", "pipe:[12345]"},
		Hidden:   []string{"./secret"},
	})
	for _, path := range []string{"pipe:[12345]/x", "relative/held", "", ".", "a/b"} {
		if f.refuses(createEntry, path) {
			t.Errorf("refuses(createEntry, %q) = true, want false", path)
		}
	}
}

func TestCreationFloorsPinPopulatedFoldersAgainstRename(t *testing.T) {
	t.Parallel()
	f := newCreationFloors(Filesystem{
		HeldFolders:   []string{"/p/.paintedwolf", "/p/.agents", "relative/held"},
		PinnedFolders: []string{"/p/.paintedwolf", "relative/pinned"},
	})
	if !f.refuses(renameSource, "/p/.paintedwolf") {
		t.Error("refuses(renameSource, /p/.paintedwolf) = false, want true")
	}
	if f.refuses(renameSource, "/p/.agents") {
		t.Error("refuses(renameSource, /p/.agents) = true, want false for unpinned HeldFolder")
	}
	if !f.refuses(placeEntry, "/p/.paintedwolf") || !f.refuses(placeEntry, "/p/.agents") {
		t.Error("HeldFolders must refuse placeEntry")
	}
	if f.refuses(createDirectory, "/p/.paintedwolf") {
		t.Error("refuses(createDirectory, /p/.paintedwolf) = true, want false")
	}
	if f.refuses(renameSource, "relative/pinned") || f.refuses(placeEntry, "relative/held") {
		t.Error("non-absolute paths must be ignored")
	}
}
