package backup

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/localdata"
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
	current := slices.Sorted(slices.Values(localdata.BackupRelDirs()))
	if !slices.Equal(upgraded.ReplaceRelDirs, current) || !slices.Equal(legacy.ReplaceRelDirs, archiveV1Directories) {
		t.Fatalf("scope upgrade directories = %v, want %v and an unchanged released manifest", upgraded.ReplaceRelDirs, current)
	}
	fromTwo := upgradeArchiveScope(formatTwo)
	if fromTwo.FormatVersion != FormatVersion || !slices.Equal(fromTwo.ReplaceRelDirs, current) || !slices.Equal(formatTwo.ReplaceRelDirs, archiveV2Directories) {
		t.Fatalf("format 2 directories = %v, want %v and an unchanged released manifest", fromTwo.ReplaceRelDirs, current)
	}
}

type GitClosureStats = gitClosureStats

var WithGitClosureStats = withGitClosureStats
