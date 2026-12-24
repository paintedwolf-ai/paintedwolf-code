package confine

import (
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// markNewFiles marks refused reads of files created after started. A creation
// time that is missing or earlier leaves the refusal as it is, so a clock set
// back or a file moved into place counts as a file from before.
func (s SandboxRefusals) markNewFiles(started time.Time) SandboxRefusals {
	if started.IsZero() {
		return s
	}
	for i, r := range s.Refusals {
		if r.Layer == FloorReadConfigured && r.Recovery == RecoverReadPath && filepath.IsAbs(r.Target) {
			s.Refusals[i].NewFile = createdAfter(r.Target, started)
		}
	}
	return s
}

func createdAfter(path string, started time.Time) bool {
	folder, err := fseffect.OpenReadRoot(filepath.Dir(path))
	if err != nil {
		return false
	}
	defer func() { _ = folder.Close() }()
	entry, err := folder.Stat(filepath.Base(path), false, nil)
	return err == nil && !entry.BirthTime.IsZero() && entry.BirthTime.After(started)
}
