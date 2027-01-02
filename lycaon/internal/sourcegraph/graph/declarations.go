package graph

import (
	"strconv"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// The digest and preorder ordinals identify a node and its enclosing node
// inside one exact syntax projection. Rebind IDs to each new generation.
func nodeID(prefix string, i int, v Node) string {
	return fingerprint(prefix, strconv.Itoa(i), strconv.Itoa(v.Parent), v.Kind, strconv.Itoa(v.Start), strconv.Itoa(v.End))
}
func filePrefix(root string, f File) string {
	return fingerprint(root, f.Path, f.Digest, f.Lang, "v1")
}

// anonymousName starts the name that a function without one is listed by.
const anonymousName = "<anonymous@"

func (a *analysis) definition(id, name, qualified, kind string, f File, n Node) {
	a.emit("definitions", id, name, qualified, kind, f.Path, int64(n.Line), int64(n.Column), f.Lang, nil, f.Digest)
	if a.defSpans == nil {
		a.defSpans = make(map[string]relation.DefinitionSpan)
	}
	a.defSpans[id] = relation.DefinitionSpan{Path: f.Path, StartByte: n.Start, EndByte: n.End, FileVersion: f.Digest}
}
