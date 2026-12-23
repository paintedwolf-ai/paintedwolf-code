//go:build unix && (!darwin || !cgo)

package descriptors

import (
	"os"
	"path/filepath"
	"strconv"
)

func countDirectory(path string, classes *[fdClassCount]int) (map[uintptr]struct{}, bool) {
	dir, err := os.Open(path)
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
			if classes != nil {
				target, err := os.Readlink(filepath.Join(path, name))
				class := FDClassOther
				if err == nil {
					class = ClassifyFDTarget(target)
				}
				classes[class]++
			}
		}
	}
	return ids, true
}
