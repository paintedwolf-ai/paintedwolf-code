package privategit

import (
	"io/fs"
	"strings"
)

// SharedIndexNames lists a split index's shared index files, which Git keeps beside the index as
// sharedindex.<hash>. A copied index cannot be read without them.
func SharedIndexNames(gitDir fs.FS) ([]string, error) {
	entries, err := fs.ReadDir(gitDir, ".")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasPrefix(e.Name(), "sharedindex.") {
			names = append(names, e.Name())
		}
	}
	return names, nil
}
