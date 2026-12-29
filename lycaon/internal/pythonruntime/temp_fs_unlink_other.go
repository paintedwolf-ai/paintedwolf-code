//go:build !unix

package pythonruntime

import (
	"path/filepath"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

func (f *ConfinedTempFS) removeEntry(rel string, dirOnly bool) experimentalsys.Errno {
	if rel == "." {
		if dirOnly {
			return experimentalsys.EINVAL
		}
		return experimentalsys.EISDIR
	}
	relOS := filepath.FromSlash(rel)
	info, err := f.root.Lstat(relOS)
	if err != nil {
		return osErrToSysErrno(err)
	}
	if dirOnly && !info.IsDir() {
		return experimentalsys.ENOTDIR
	}
	if !dirOnly && info.IsDir() {
		return experimentalsys.EISDIR
	}
	return osErrToSysErrno(f.root.Remove(relOS))
}
