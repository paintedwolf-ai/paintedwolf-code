//go:build linux

package workerplacement

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fspath"
)

func volumeOf(path string) (Volume, error) {
	var stat unix.Stat_t
	if err := unix.Stat(path, &stat); err != nil {
		return Volume{}, err
	}
	points, err := fspath.MountPoints()
	if err != nil {
		return Volume{}, err
	}
	root := fspath.MountPointOf(points, path)
	if root == "" {
		return Volume{}, fmt.Errorf("no mount point for %s", path)
	}
	return Volume{ID: stat.Dev, Root: root}, nil
}

func readOnlyFilesystem(err error) bool {
	return errors.Is(err, unix.EROFS)
}

func fallbackParents() []string {
	return []string{"/var/tmp"}
}

// A branch can hold unsealed work, which tmpfs loses at a restart.
func filesystemIsVolatile(path string) bool {
	var mount unix.Statfs_t
	if err := unix.Statfs(path, &mount); err != nil {
		return false
	}
	return mount.Type == unix.TMPFS_MAGIC
}

// No Linux mount option maps this; a filesystem without owners fails the mode check.
func volumeIgnoresOwnership(string) bool { return false }

const cacheDirTag = "Signature: 8a477f597d28d172789f06886806bc55\n# Painted Wolf Code worker branches. Rebuilt on demand.\n"

// Linux has no system-wide exclusion. CACHEDIR.TAG reaches backup tools that honor
// the convention; .trackerignore reaches GNOME search. The dot name keeps the folder
// out of most desktop indexers by their default settings.
func excludeFromBackupsAndIndexing(folder string) error {
	return errors.Join(
		writeFolderFile(filepath.Join(folder, "CACHEDIR.TAG"), []byte(cacheDirTag)),
		writeFolderFile(filepath.Join(folder, ".trackerignore"), nil),
	)
}
