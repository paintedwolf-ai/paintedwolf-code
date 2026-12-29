package checkpoint

import (
	"bytes"
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// Differences compares the live or disconnected working state to a publication.
// Reverting a published change is itself a difference.
func (m Manifest) Differences(changes []layeredfs.ChangeEntry) ([]layeredfs.PathChange, error) {
	saved := make(map[layeredfs.QualifiedPath]ManifestEntry, len(m.Entries))
	for _, e := range m.Entries {
		if _, exists := saved[e.Path]; exists {
			return nil, fmt.Errorf("duplicate checkpoint entry %v", e.Path)
		}
		saved[e.Path] = e
	}
	var out []layeredfs.PathChange
	for _, ch := range changes {
		e, ok := saved[ch.Path]
		if !ok || ch.Deleted != e.Deleted || ch.Kind != e.Kind || ch.DirectoryReplaced != e.DirectoryReplaced ||
			!ch.Deleted && !sameFinal(ch.Final, e.Final) {
			base := ch.Base.Kind
			if ok && !e.Deleted {
				base = e.Kind
			}
			out = append(out, layeredfs.PathChange{
				Path: ch.Path, Kind: layeredfs.ObservedKind(ch.Kind, base, ch.Deleted), Deleted: ch.Deleted,
			})
		}
		delete(saved, ch.Path)
	}
	// Reverting an addition removes the published entry. Reverting a
	// modification or deletion restores the original kind.
	for path, e := range saved {
		deleted := e.Base.Kind == layeredfs.EntryAbsent
		out = append(out, layeredfs.PathChange{
			Path: path, Kind: layeredfs.ObservedKind(e.Base.Kind, e.Kind, deleted), Deleted: deleted,
		})
	}
	return out, nil
}

func sameFinal(a, b layeredfs.ChangeFinalAttr) bool {
	return a.SHA256 == b.SHA256 && a.Mode == b.Mode && a.LinkTarget == b.LinkTarget &&
		slices.Equal(a.HardLinkPaths, b.HardLinkPaths) && maps.EqualFunc(a.Xattrs, b.Xattrs, bytes.Equal)
}
