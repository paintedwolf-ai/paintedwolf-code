package gitrepo

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

var storedObject = regexp.MustCompile(`(?:^|/)\.git/objects/([0-9a-f]{2})/([0-9a-f]{38}|[0-9a-f]{62})$`)

// StoredObjectFile names the file in which the repository at root stores an
// object on its own.
func StoredObjectFile(root, object string) string {
	return filepath.Join(WorktreeEntry(root), "objects", object[:2], object[2:])
}

// StoredObject returns the object whose file path names.
func StoredObject(path string) (string, bool) {
	parts := storedObject.FindStringSubmatch(filepath.ToSlash(path))
	if parts == nil {
		return "", false
	}
	return strings.Join(parts[1:], ""), true
}

// IsStoredObject reports whether the file at path is one in a repository's
// object storage, or a link that leads to one.
func IsStoredObject(path string) bool {
	if _, named := StoredObject(path); named {
		return true
	}
	_, reached := StoredObject(fspath.CanonicalPath(path))
	return reached
}
