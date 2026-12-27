package checkpoint

import (
	"bytes"
	"maps"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// landingMetadata takes the project's values where the worker made no edit.
// A worker resolution decides only the fields that both changed differently.
func landingMetadata(entry ManifestEntry, base layeredfs.BaseCapture, cur TargetObservation) (layeredfs.ChangeFinalAttr, bool) {
	final := entry.Final
	if entry.Deleted || (entry.Kind != layeredfs.EntryRegular && entry.Kind != layeredfs.EntryDirectory) || cur.Kind == layeredfs.EntryAbsent || cur.Kind == layeredfs.EntrySymlink {
		return final, false
	}
	conflict := false
	switch {
	case final.Mode.Perm() == base.Mode.Perm():
		final.Mode = final.Mode&^0777 | cur.Mode.Perm()
	case cur.Mode.Perm() != base.Mode.Perm() && cur.Mode.Perm() != final.Mode.Perm():
		conflict = true
	}
	attrs := make(map[string][]byte, len(cur.Xattrs))
	maps.Copy(attrs, cur.Xattrs)
	for name := range base.Xattrs {
		if _, ok := final.Xattrs[name]; !ok {
			if _, present := cur.Xattrs[name]; present && !sameAttribute(base.Xattrs, cur.Xattrs, name) {
				conflict = true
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
