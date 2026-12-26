package blueprintfiles

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Only a project folder that is there can say that it has no blueprint.
func TestContentTellsAMissingBlueprintFromAnUnreadOne(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "write blueprint", WriteBlueprintFile(root, "plans/kept.md", "body"))
	limit := maxBlueprintFileBytes
	t.Cleanup(func() { maxBlueprintFileBytes = limit })
	for _, tc := range []struct {
		name, dir, path string
		limit           int64
		want            string
		unread          bool
	}{
		{name: "kept", dir: root, path: "plans/kept.md", limit: limit, want: "body"},
		{name: "missing file", dir: root, path: "plans/none.md", limit: limit},
		{name: "missing folder", dir: root, path: "none/plan.md", limit: limit},
		{name: "folder is a file", dir: root, path: "plans/kept.md/plan.md", limit: limit},
		{name: "a folder", dir: root, path: "plans", limit: limit},
		{name: "outside the project", dir: root, path: "../plan.md", limit: limit},
		{name: "no project", path: "plans/kept.md", limit: limit},
		{name: "project folder away", dir: filepath.Join(root, "away"), path: "plans/kept.md", limit: limit, unread: true},
		{name: "too large to read", dir: root, path: "plans/kept.md", limit: 1, unread: true},
	} {
		maxBlueprintFileBytes = tc.limit
		if got, err := Content(tc.dir, tc.path); got != tc.want || (err != nil) != tc.unread {
			t.Errorf("%s: content %q, %v", tc.name, got, err)
		}
	}
}
