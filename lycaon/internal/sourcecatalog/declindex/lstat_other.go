//go:build !darwin

package declindex

import "os"

func lstatInRoot(root *os.Root, _ *rootFileOpener, path string) (os.FileInfo, error) {
	return root.Lstat(path)
}

func sameRootFile(a, b os.FileInfo) bool { return os.SameFile(a, b) }
