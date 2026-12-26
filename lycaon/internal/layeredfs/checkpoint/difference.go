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
func (m Manifest) Differences(changes []layeredfs.ChangeEntry) ([]layeredfs.QualifiedPath, error) {
	saved := make(map[layeredfs.QualifiedPath]ManifestEntry, len(m.Entries))
	for _, e := range m.Entries {
		if _, exists := saved[e.Path]; exists {
			return nil, fmt.Errorf("duplicate checkpoint entry %v", e.Path)
		}
		saved[e.Path] = e
	}
	var out []layeredfs.QualifiedPath
	for _, ch := range changes {
		e, ok := saved[ch.Path]
		if !ok || ch.Deleted != e.Deleted || ch.Kind != e.Kind || ch.DirectoryReplaced != e.DirectoryReplaced ||
			!ch.Deleted && !sameFinal(ch.Final, e.Final) {
			out = append(out, ch.Path)
		}
		delete(saved, ch.Path)
	}
	for path := range saved {
		out = append(out, path)
	}
	return out, nil
}

func sameFinal(a, b layeredfs.ChangeFinalAttr) bool {
	return a.SHA256 == b.SHA256 && a.Mode == b.Mode && a.LinkTarget == b.LinkTarget &&
		slices.Equal(a.HardLinkPaths, b.HardLinkPaths) && maps.EqualFunc(a.Xattrs, b.Xattrs, bytes.Equal)
}
