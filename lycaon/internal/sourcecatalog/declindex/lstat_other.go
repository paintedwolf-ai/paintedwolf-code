//go:build !darwin && !linux

package declindex

import "os"

// lstatInRoot stats path relative to root without following a symlink in any
// path component (neither parent directories nor the leaf).
func lstatInRoot(root *os.Root, _ *rootFileOpener, path string) (os.FileInfo, error) {
	return lstatInRootWalk(root, path)
}

func sameRootFile(a, b os.FileInfo) bool { return os.SameFile(a, b) }
