//go:build !windows

package sessions

import (
	"io/fs"
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
)

type unixPinnedRootHandle struct {
	root *os.Root
}

func (h unixPinnedRootHandle) Stat() (fs.FileInfo, error) {
	return h.root.Stat(".")
}

func (h unixPinnedRootHandle) Close() error {
	return h.root.Close()
}

func openPinnedRootHandle(path string) (pinnedRootHandle, fs.FileInfo, error) {
	root, err := os.OpenRoot(fspath.DirectoryRootPath(path))
	if err != nil {
		return nil, nil, err
	}
	statInfo, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, nil, err
	}
	return unixPinnedRootHandle{root: root}, statInfo, nil
}
