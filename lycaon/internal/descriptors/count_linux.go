package descriptors

import (
	"os"
	"path/filepath"
	"strconv"
)

func countNativeFDs() (map[uintptr]struct{}, [fdClassCount]int, bool) {
	return countClassifiedDirectory("/proc/self/fd")
}

func countClassifiedDirectory(path string) (map[uintptr]struct{}, [fdClassCount]int, bool) {
	var classes [fdClassCount]int
	dir, err := os.Open(path) // #nosec G304 -- procfs descriptor directory
	if err != nil {
		return nil, classes, false
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, classes, false
	}
	selfFD := int(dir.Fd())
	ids := make(map[uintptr]struct{}, len(names))
	for _, name := range names {
		id, err := strconv.Atoi(name)
		if err != nil || id == selfFD {
			continue
		}
		ids[uintptr(id)] = struct{}{}
		target, linkErr := os.Readlink(filepath.Join(path, name))
		if linkErr != nil {
			classes[FDClassOther]++
			continue
		}
		classes[ClassifyFDTarget(target)]++
	}
	return ids, classes, true
}
