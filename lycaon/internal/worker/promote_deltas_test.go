package worker

import (
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/pkg/api"
)

// Each path tells the worker's own lines, whether it lands cleanly or not, and
// a path without text or with an unknown version tells none.
func TestPathDeltasTellWhoChangedWhat(t *testing.T) {
	file := func(text string) checkpoint.Content { return checkpoint.Content{Body: []byte(text)} }
	got := PromoteAssessment{
		primary: map[string]promotePrimarySnapshot{
			"edited": {exists: true, content: file("a\nb\n")},
			"added":  {},
			"gone":   {exists: true, content: file("a\n")},
			"binary": {exists: true, content: file("a\x00")},
			"unread": {unread: true},
		},
		MergeResults: []PromoteMergeResult{
			{Path: "edited", Content: file("a\nc\n")}, {Path: "added", Content: file("new\n")},
			{Path: "binary", Content: file("b\x00")}, {Path: "unread", Content: file("b\n")},
		},
		DeletedPaths: []string{"gone"},
		Conflicts: []PromoteConflict{
			{Path: "conflict", Base: "base\n", Primary: "project\n", Branch: "worker\n"},
			{Path: "no base", Primary: "project\n", Branch: "worker\n", baseUnknown: true},
		},
	}.pathDeltas()
	for path, want := range map[string]api.WorkerPathDelta{
		"edited":   {Worker: "- b\n+ c"},
		"added":    {Worker: "+ new"},
		"gone":     {Worker: "- a"},
		"binary":   {},
		"unread":   {},
		"conflict": {Worker: "- base\n+ worker", Project: "- base\n+ project"},
		"no base":  {},
	} {
		if got[path] != want {
			t.Errorf("%s: %+v, want %+v", path, got[path], want)
		}
	}
}
