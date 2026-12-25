//go:build !unix

package sessions

import "os"

// openAnchoredRegularFile opens a single-component regular file relative to an
// already-verified parent os.Root and rejects symlinks/reparse points and
// non-regular files.
func openAnchoredRegularFile(parentDir *os.Root, name string) (*os.File, error) {
	lstatInfo, err := parentDir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, errCredentialIdentityMismatch
	}
	file, err := parentDir.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(lstatInfo, info) {
		_ = file.Close()
		return nil, errCredentialIdentityMismatch
	}
	return file, nil
}
