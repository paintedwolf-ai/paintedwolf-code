package worker

import (
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// pathDeltas says line by line what changed in each path. For a path that lands
// without a conflict, the worker's change is what the landing does to the
// project's file. A path without text, or with a version that is not known, has
// no delta.
func (a PromoteAssessment) pathDeltas() map[string]api.WorkerPathDelta {
	out := make(map[string]api.WorkerPathDelta, len(a.Conflicts)+len(a.MergeResults)+len(a.DeletedPaths))
	for _, c := range a.Conflicts {
		out[c.Path] = api.WorkerPathDelta{Worker: c.baseDelta(), Project: c.projectDelta()}
	}
	lands := func(path string, landed sideVersion) {
		var before sideVersion
		switch primary := a.primary[path]; {
		case primary.unread:
			return
		case primary.exists:
			before = versionOf(primary.content)
		}
		was, known := before.text()
		if !known {
			return
		}
		if is, known := landed.text(); known {
			out[path] = api.WorkerPathDelta{Worker: BranchDelta(was, is)}
		}
	}
	for _, merged := range a.MergeResults {
		lands(merged.Path, versionOf(merged.Content))
	}
	for _, path := range a.DeletedPaths {
		lands(path, sideVersion{})
	}
	return out
}

// text is the version's text. It is not known for a version that was not read,
// is too large to show or is no text.
func (v sideVersion) text() (string, bool) {
	if !v.exists {
		return "", true
	}
	if !v.read || len(v.body) > promoteConflictMaxFileBytes {
		return "", false
	}
	value, _, err := textfile.Decode(v.body, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
	return value, err == nil
}
