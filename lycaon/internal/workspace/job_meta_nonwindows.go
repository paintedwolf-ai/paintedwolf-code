//go:build !windows

package workspace

import (
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
)

func heldMetaIdentity(dir *os.Root) (string, error) {
	parent, err := dir.Open(".")
	if err != nil {
		return "", err
	}
	defer func() { _ = parent.Close() }()
	return fspath.FileIdentity(parent)
}
