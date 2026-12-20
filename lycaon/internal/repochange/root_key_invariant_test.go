package repochange

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Registering a watcher under any spelling of a root (physical, symlinked,
// relative, or with a trailing separator) must agree with Coverage, DirWatched,
// and CloseRoot under every other spelling.
func TestRootKeyNormalizesAllSpellings(t *testing.T) {
	base := t.TempDir()
	realRoot := filepath.Join(base, "real")
	subDir := filepath.Join(realRoot, "sub")
	testutil.FailErr(t, "mkdir real/sub", os.MkdirAll(subDir, 0o755))

	symlinkRoot := filepath.Join(base, "alias")
	testutil.FailErr(t, "symlink alias", os.Symlink(realRoot, symlinkRoot))

	physicalRoot, err := filepath.EvalSymlinks(realRoot)
	testutil.FailErr(t, "eval symlinks", err)

	t.Chdir(base)

	type spelling struct {
		name string
		path string
	}
	spellings := []spelling{
		{name: "physical", path: physicalRoot},
		{name: "symlink", path: symlinkRoot},
		{name: "relative", path: filepath.Join(".", "real")},
		{name: "relative_symlink", path: filepath.Join(".", "alias")},
		{name: "trailing_sep", path: realRoot + string(os.PathSeparator)},
		{name: "symlink_trailing_sep", path: symlinkRoot + string(os.PathSeparator)},
	}

	for _, regSpec := range spellings {
		t.Run("register_"+regSpec.name, func(t *testing.T) {
			reg := newWatcherRegistry()
			t.Cleanup(reg.CloseAll)

			reg.Ensure(t.Context(), regSpec.path)
			reg.SeedExisting(t.Context(), regSpec.path, []WatchDirectory{
				{Path: realRoot, EntryCount: 1},
				{Path: subDir, EntryCount: 0},
			})

			for _, querySpec := range spellings {
				cov := reg.Coverage(querySpec.path)
				if !cov.Watching {
					t.Errorf("registered %s (%q), Coverage(%s=%q).Watching = false, want true",
						regSpec.name, regSpec.path, querySpec.name, querySpec.path)
				}
				if !reg.DirWatched(querySpec.path, ".") {
					t.Errorf("registered %s (%q), DirWatched(%s=%q, \".\") = false, want true",
						regSpec.name, regSpec.path, querySpec.name, querySpec.path)
				}
				if !reg.DirWatched(querySpec.path, "sub") {
					t.Errorf("registered %s (%q), DirWatched(%s=%q, \"sub\") = false, want true",
						regSpec.name, regSpec.path, querySpec.name, querySpec.path)
				}
			}

			closeSpec := spellings[len(spellings)-1]
			if closeSpec.name == regSpec.name {
				closeSpec = spellings[0]
			}
			reg.CloseRoot(closeSpec.path)
			for _, querySpec := range spellings {
				if cov := reg.Coverage(querySpec.path); cov.Watching {
					t.Errorf("after CloseRoot(%s=%q), Coverage(%s=%q).Watching = true, want false",
						closeSpec.name, closeSpec.path, querySpec.name, querySpec.path)
				}
			}
		})
	}
}
