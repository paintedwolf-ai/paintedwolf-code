//go:build !windows

package workspace

import (
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
)

func writeHeldMeta(dir *os.Root, meta JobMeta) error {
	parent, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	identity, err := fspath.FileIdentity(parent)
	if err != nil {
		return err
	}
	return writeJobMeta(filepath.Clean(dir.Name()), meta, identity)
}
