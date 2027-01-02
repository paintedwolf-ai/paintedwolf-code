package checkpoint

import (
	"bytes"
	"maps"
	"os"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// landingMetadata takes the project's values where the worker made no edit.
// A worker resolution decides only the fields that both changed differently.
func landingMetadata(entry ManifestEntry, base layeredfs.BaseCapture, cur TargetObservation, choice ResolutionChoice) (layeredfs.ChangeFinalAttr, bool) {
	final := entry.Final
	if entry.Deleted || (entry.Kind != layeredfs.EntryRegular && entry.Kind != layeredfs.EntryDirectory) || base.Kind == "" || cur.Kind != entry.Kind {
		return final, false
	}
	var conflict bool
	if base.Kind == entry.Kind {
		final.Mode, conflict = LandingMode(base.Mode, final.Mode, cur.Mode, choice)
	} else {
		base.Xattrs = nil
		final.Mode, conflict = AddedMode(final.Mode, cur.Mode, choice)
	}
	attrs := make(map[string][]byte, len(cur.Xattrs))
	maps.Copy(attrs, cur.Xattrs)
	for name := range base.Xattrs {
		if _, ok := final.Xattrs[name]; !ok {
			if _, present := cur.Xattrs[name]; present && !sameAttribute(base.Xattrs, cur.Xattrs, name) {
				conflict = true
				if choice == ResolutionManualBytes {
					continue
				}
			}
			delete(attrs, name)
		}
	}
	for name, value := range final.Xattrs {
		if sameAttribute(base.Xattrs, final.Xattrs, name) {
			continue
		}
		if !sameAttribute(base.Xattrs, cur.Xattrs, name) && !sameAttribute(final.Xattrs, cur.Xattrs, name) {
			conflict = true
			if choice == ResolutionManualBytes {
				continue
			}
		}
		attrs[name] = value
	}
	final.Xattrs = attrs
	return final, conflict
}

func sameAttribute(a, b map[string][]byte, name string) bool {
	x, xok := a[name]
	y, yok := b[name]
	return xok == yok && bytes.Equal(x, y)
}

func sameAttributes(a, b map[string][]byte) bool {
	return maps.EqualFunc(a, b, bytes.Equal)
}

// LandingMode merges permission edits on three entries of the same kind.
func LandingMode(base, worker, project os.FileMode, choice ResolutionChoice) (os.FileMode, bool) {
	if worker.Perm() == base.Perm() {
		return worker&^0777 | project.Perm(), false
	}
	if project.Perm() == base.Perm() {
		return worker, false
	}
	return AddedMode(worker, project, choice)
}

// AddedMode settles the permissions of an entry that both sides gave theirs.
func AddedMode(worker, project os.FileMode, choice ResolutionChoice) (os.FileMode, bool) {
	overlap := project.Perm() != worker.Perm()
	if overlap && choice == ResolutionManualBytes {
		return project, true
	}
	return worker, overlap
}
