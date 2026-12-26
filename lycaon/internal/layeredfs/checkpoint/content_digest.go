package checkpoint

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// contentEntry is what one path hands over. When, by which publication and from which file it was
// captured is left out: the same content captured again has the same digest.
type contentEntry struct {
	Path              layeredfs.QualifiedPath
	Kind              layeredfs.EntryKind
	Deleted           bool
	DirectoryReplaced bool
	Final             contentAttr
	HardLinks         []layeredfs.QualifiedPath `json:",omitempty"`
	Base              contentAttr
	Candidates        []contentAttr `json:",omitempty"`
}

type contentAttr struct {
	Kind   layeredfs.EntryKind
	Mode   fs.FileMode
	SHA256 string
	Link   string
	Xattrs map[string][]byte `json:",omitempty"`
}

func baseContent(base layeredfs.BaseCapture) contentAttr {
	return contentAttr{Kind: base.Kind, Mode: base.Mode, SHA256: base.SHA256, Link: base.LinkTarget, Xattrs: base.Xattrs}
}

func byPath(a, b layeredfs.QualifiedPath) int {
	if order := strings.Compare(a.RootID, b.RootID); order != 0 {
		return order
	}
	return strings.Compare(a.Rel, b.Rel)
}

// ContentDigest names what this checkpoint hands over: the changes to each path, against what they were
// made, and where the worker's refs stand. Two checkpoints with one digest are interchangeable.
func (m Manifest) ContentDigest() (string, error) {
	content := struct {
		WorkerID string
		Parents  []string `json:",omitempty"`
		Entries  []contentEntry
		HeadRef  string
		Refs     map[string]string      `json:",omitempty"`
		Roots    map[string]RootGitRefs `json:",omitempty"`
	}{WorkerID: m.WorkerID, Parents: m.ParentCheckpoints, HeadRef: m.PrivateGit.HeadRef, Refs: m.PrivateGit.Refs, Roots: m.PrivateGit.Roots}
	for _, e := range m.Entries {
		links := slices.Clone(e.Final.HardLinkPaths)
		slices.SortFunc(links, byPath)
		entry := contentEntry{
			Path: e.Path, Kind: e.Kind, Deleted: e.Deleted, DirectoryReplaced: e.DirectoryReplaced, HardLinks: links,
			Final: contentAttr{Mode: e.Final.Mode, SHA256: e.Final.SHA256, Link: e.Final.LinkTarget, Xattrs: e.Final.Xattrs},
			Base:  baseContent(e.Base),
		}
		for _, candidate := range e.CandidateBases {
			entry.Candidates = append(entry.Candidates, baseContent(candidate))
		}
		content.Entries = append(content.Entries, entry)
	}
	slices.SortFunc(content.Entries, func(a, b contentEntry) int { return byPath(a.Path, b.Path) })
	raw, err := json.Marshal(content)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
