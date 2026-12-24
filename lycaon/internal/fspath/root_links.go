package fspath

import (
	"os"
	"path/filepath"
	"sync"
)

// RootLinks maps each folder that a link at the filesystem root leads to, to
// that link, as /private/etc to /etc on macOS. Documentation and rules name such
// a folder by its link.
var RootLinks = sync.OnceValue(func() map[string]string {
	links := map[string]string{}
	root := string(filepath.Separator)
	entries, err := os.ReadDir(root)
	if err != nil {
		return links
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		link := root + entry.Name()
		if folder, ok := CanonicalExistingPath(link); ok && folder != root {
			links[folder] = link
		}
	}
	return links
})
