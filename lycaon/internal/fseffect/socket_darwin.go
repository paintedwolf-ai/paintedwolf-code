//go:build darwin

package fseffect

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// socketBindPath queries the held parent directory fd's live path via the
// existing Darwin F_GETPATH helper. Combined with post-bind Fstatat on parentFD
// and self-probe verification, this guarantees the bound socket belongs to the
// pinned parent directory.
func socketBindPath(parentFD int, name string) (string, error) {
	dupFD, err := unix.FcntlInt(uintptr(parentFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(dupFD), "") // #nosec G115 -- dupFD is a valid non-negative descriptor
	defer func() { _ = f.Close() }()
	dirPath, err := readDirectoryPath(f, "")
	if err != nil {
		return "", err
	}
	return filepath.Join(dirPath, name), nil
}
