package fspath

import (
	"fmt"
	"os"
)

// TemporaryDirectory creates a directory under parent, or under the system
// temporary folder when parent is empty, and returns its physical path. A
// program started there reports paths from the physical folder, so callers that
// compare those paths need the same spelling.
func TemporaryDirectory(parent, pattern string) (string, error) {
	created, err := os.MkdirTemp(parent, pattern)
	if err != nil {
		return "", err
	}
	physical := CanonicalPath(created)
	if physical == "" {
		_ = os.Remove(created)
		return "", fmt.Errorf("resolve temporary directory %s", created)
	}
	return physical, nil
}
