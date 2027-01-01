package fspath

import (
	"fmt"
	"os"
	"strings"
)

// LastingIdentity is EntryIdentity for a comparison that must never take one
// entry for another. Where the filesystem cannot tell a reused inode number, it
// adds the time of the last change, so an entry changed since counts as another.
func LastingIdentity(path string) (string, error) {
	identity, err := EntryIdentity(path)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	return lastingIdentity(identity, ObserveFile(info)), nil
}

func lastingIdentity(identity string, seen FileObservation) string {
	// The rest is an inode number alone, or with a birth time or a file handle.
	_, mark, _ := strings.Cut(identityWithoutDevice(identity), ":")
	if mark != "" && mark != "0:0" {
		return identity
	}
	return fmt.Sprintf("%s:changed:%d", identity, seen.Changed)
}
