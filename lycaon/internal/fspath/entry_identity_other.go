//go:build !darwin && !linux && !windows

package fspath

import (
	"fmt"
	"os"
)

func EntryIdentity(string) (string, error) { return "", fmt.Errorf("filesystem identity unavailable") }

func SameFilesystem(string, string) (bool, error) {
	return false, fmt.Errorf("filesystem identity unavailable")
}

func identityWithoutDevice(identity string) string { return identity }

func FileIdentity(*os.File) (string, error) {
	return "", fmt.Errorf("filesystem identity unavailable")
}

// StatDevIno extracts the underlying OS device and inode pair from info when available.
func StatDevIno(os.FileInfo) (uint64, uint64, bool) { return 0, 0, false }

// LinkCount returns 0 for nil and 1 when Unix hard-link metadata is unavailable.
func LinkCount(info os.FileInfo) uint64 {
	if info == nil {
		return 0
	}
	return 1
}
