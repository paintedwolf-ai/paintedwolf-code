package gitrepo

import (
	"path/filepath"
	"regexp"
	"strings"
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
