package backup

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestArchiveVersionsRequireTheirExactReplacementScope(t *testing.T) {
	t.Parallel()
	legacy := Manifest{FormatVersion: 1, ReplaceRelPaths: slices.Clone(archiveV1Files),
		ReplaceRelDirs: slices.Clone(archiveV1Directories),
		Files:          []FileEntry{{RelPath: "store.db", Kind: fileKindRegular, Mode: 0600, SHA256: strings.Repeat("a", 64)}},
	}
	formatTwo := legacy
	formatTwo.FormatVersion = 2
	formatTwo.ReplaceRelPaths = slices.Clone(archiveV2Files)
	for _, name := range []string{"released", "released format 2", "current", "missing file", "duplicate file", "future file", "future directory", "missing directory", "unknown version"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			manifest := legacy
			manifest.ReplaceRelPaths = slices.Clone(legacy.ReplaceRelPaths)
			manifest.ReplaceRelDirs = slices.Clone(legacy.ReplaceRelDirs)
			switch name {
			case "released format 2":
				manifest = formatTwo
				manifest.ReplaceRelPaths = slices.Clone(formatTwo.ReplaceRelPaths)
			case "future directory":
				manifest = formatTwo
				manifest.ReplaceRelDirs = append(slices.Clone(formatTwo.ReplaceRelDirs), "worker-recovery")
			case "current":
				manifest = upgradeArchiveScope(manifest)
			case "missing file":
				manifest.ReplaceRelPaths = manifest.ReplaceRelPaths[1:]
			case "duplicate file":
				manifest.ReplaceRelPaths = append(manifest.ReplaceRelPaths, "store.db")
			case "future file":
				manifest.ReplaceRelPaths = append(manifest.ReplaceRelPaths, "command-programs.yaml")
			case "missing directory":
				manifest.ReplaceRelDirs = manifest.ReplaceRelDirs[1:]
			case "unknown version":
				manifest.FormatVersion = FormatVersion + 1
			}
			err := validateManifestEntries(manifest, localdata.BackupRelPaths(), localdata.BackupRelDirs(), map[string]uint64{"store.db": 0})
			accepted := name == "released" || name == "released format 2" || name == "current"
			if (err == nil) != accepted {
				t.Fatalf("scope verdict = %v, want accepted %v", err, accepted)
			}
		})
	}
	upgraded := upgradeArchiveScope(legacy)
	if upgraded.FormatVersion != FormatVersion || !slices.Contains(upgraded.ReplaceRelPaths, "command-programs.yaml") || slices.Contains(legacy.ReplaceRelPaths, "command-programs.yaml") {
		t.Fatal("scope upgrade must add the new path without mutating the released manifest")
	}
	if !slices.Contains(upgraded.ReplaceRelDirs, "worker-recovery") || slices.Contains(legacy.ReplaceRelDirs, "worker-recovery") {
		t.Fatal("scope upgrade must add worker-recovery without mutating the released manifest")
	}
	fromTwo := upgradeArchiveScope(formatTwo)
	if fromTwo.FormatVersion != FormatVersion || !slices.Contains(fromTwo.ReplaceRelDirs, "worker-recovery") || slices.Contains(formatTwo.ReplaceRelDirs, "worker-recovery") {
		t.Fatal("a format 2 scope must gain worker-recovery without mutating the released manifest")
	}
}

type GitClosureStats = gitClosureStats

var WithGitClosureStats = withGitClosureStats

// An older archive could not hold every device file of this build, so its
// silence about one is no reason to remove it. State bound to the replaced
// store goes with that store.
func TestAnOlderArchiveReplacesOnlyWhatItCouldHold(t *testing.T) {
	t.Parallel()
	for version := 1; version < FormatVersion; version++ {
		files, directories, err := archiveScope(version, nil, nil)
		testutil.FailErr(t, "read archived scope", err)
		upgraded := upgradeArchiveScope(Manifest{FormatVersion: version, ReplaceRelPaths: files, ReplaceRelDirs: directories})
		replaced := append(slices.Clone(upgraded.ReplaceRelPaths), upgraded.ReplaceRelDirs...)
		held := append(slices.Clone(files), directories...)
		for _, name := range append(localdata.BackupRelPaths(), localdata.BackupRelDirs()...) {
			entry, _ := localdata.LookupConfigRootEntry(name)
			if want := slices.Contains(held, name) || entry.StoreCoupled; slices.Contains(replaced, name) != want {
				t.Errorf("restoring format %d replaces %s = %t, want %t", version, name, !want, want)
			}
		}
	}
}
