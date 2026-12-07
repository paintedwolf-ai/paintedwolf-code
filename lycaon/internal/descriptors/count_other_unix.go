//go:build unix && !linux && (!darwin || !cgo)

package descriptors

import (
	"os"
	"strconv"
)

func countNativeFDs() (map[uintptr]struct{}, [fdClassCount]int, bool) {
	var classes [fdClassCount]int
	ids, ok := countDirectory("/dev/fd")
	return ids, classes, ok
}

func countDirectory(path string) (map[uintptr]struct{}, bool) {
	dir, err := os.Open(path) // #nosec G304 -- process descriptor directory
	if err != nil {
		return nil, false
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, false
	}
	ids := make(map[uintptr]struct{}, len(names))
	for _, name := range names {
		id, err := strconv.Atoi(name)
		if err == nil && id != int(dir.Fd()) {
			ids[uintptr(id)] = struct{}{}
		}
	}
	return ids, true
}
