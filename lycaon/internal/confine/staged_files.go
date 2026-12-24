package confine

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/protectedpath"
)

// StagedFileClosed reports whether tools must treat path as absent: a write of
// this engine is staging it, or it was kept from a stopped write of a protected
// file.
func StagedFileClosed(path string) bool {
	if fseffect.IsStaging(filepath.Dir(path), filepath.Base(path)) {
		return true
	}
	target, kept := fseffect.KeptTarget(path)
	return kept && (protectedpath.IsCredentialFile(target) || ClassifyBlockedWrite(target).Kind != WriteSubjectOrdinary)
}
