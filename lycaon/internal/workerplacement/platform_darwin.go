//go:build darwin

package workerplacement

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func volumeOf(path string) (Volume, error) {
	var stat unix.Stat_t
	if err := unix.Stat(path, &stat); err != nil {
		return Volume{}, err
	}
	var mount unix.Statfs_t
	if err := unix.Statfs(path, &mount); err != nil {
		return Volume{}, err
	}
	root := unix.ByteSliceToString(mount.Mntonname[:])
	if root == "" {
		return Volume{}, fmt.Errorf("volume of %s has no mount point", path)
	}
	return Volume{ID: uint64(stat.Dev), Root: root}, nil // #nosec G115 -- stat.Dev is a non-negative device ID
}

func readOnlyFilesystem(err error) bool {
	return errors.Is(err, unix.EROFS)
}

func fallbackParents() []string {
	return []string{"/private/var/tmp"}
}

func filesystemIsVolatile(string) bool { return false }

// External volumes commonly mount this way, and every user then owns every file.
func volumeIgnoresOwnership(path string) bool {
	var mount unix.Statfs_t
	if err := unix.Statfs(existingAncestor(path), &mount); err != nil {
		return false
	}
	return mount.Flags&unix.MNT_IGNORE_OWNERSHIP != 0
}

// Binary property list of the string "com.apple.backupd", the value Time Machine
// stores for an excluded item.
var backupExcludeValue = append(append([]byte("bplist00_\x10\x11"), "com.apple.backupd"...),
	0x08, 0, 0, 0, 0, 0, 0, 1, 1, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 28)

const backupExcludeAttribute = "com.apple.metadata:com_apple_backup_excludeItem"

// The .noindex name and this file keep Spotlight out; the attribute keeps Time
// Machine out. Backup tools that ignore the attribute are outside this adapter.
func excludeFromBackupsAndIndexing(folder *os.Root) error {
	dir, err := folder.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return errors.Join(
		unix.Fsetxattr(int(dir.Fd()), backupExcludeAttribute, backupExcludeValue, 0),
		writeExclusions(folder),
	)
}

func exclusionFiles() map[string]string {
	return map[string]string{".metadata_never_index": ""}
}
