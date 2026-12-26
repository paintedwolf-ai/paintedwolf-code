//go:build !darwin && !linux

package workerplacement

import (
	"errors"
	"os"
)

func volumeOf(string) (Volume, error) {
	return Volume{}, errors.New("volume identity is not available on this platform")
}

func readOnlyFilesystem(error) bool { return false }

func fallbackParents() []string { return nil }

func filesystemIsVolatile(string) bool { return false }

func volumeIgnoresOwnership(string) bool { return false }

func privateOwner(os.FileInfo, int) bool { return true }

func readPrivateFile(folder *os.Root, name string) ([]byte, error) {
	return folder.ReadFile(name)
}

func excludeFromBackupsAndIndexing(*os.Root) error { return nil }

func exclusionFiles() map[string]string {
	return map[string]string{}
}
