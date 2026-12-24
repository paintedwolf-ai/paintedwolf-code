package confine

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/protectedpath"
)

// addStagedFileFloor closes the names that a write stages a protected file
// under. No grant opens them: a grant names the file itself.
func addStagedFileFloor(rules *FilesystemRules, specs []HardDenyWriteSpec, reads []fsMatch) {
	var writes []fsMatch
	for _, spec := range specs {
		if spec.Layer == FloorProtected {
			writes = append(writes, fsMatch{subpath: spec.Subpath, layer: spec.Layer})
		}
	}
	rules.add(fsRule{op: opWrite, matches: stagedNames(writes)})
	rules.add(fsRule{op: opRead, matches: stagedNames(reads)})
}

func stagedNames(files []fsMatch) []fsMatch {
	var out []fsMatch
	for _, file := range files {
		folder, name := filepath.Dir(file.subpath), filepath.Base(file.subpath)
		if folder == file.subpath {
			continue
		}
		pattern := fseffect.StagedNamePattern(name, protectedpath.FoldedLiteral)
		out = append(out, fsMatch{subpath: folder, regex: "/" + pattern + "$", layer: file.layer})
	}
	return out
}
