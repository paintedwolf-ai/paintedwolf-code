package checkpoint

import (
	"testing"

	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReviewedTurnCoverage(t *testing.T) {
	for _, scenario := range []string{"delayed", "retired", "missing-later", "same-path", "failed", "primary-namesake"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			store, dir := newTestCheckpointStore(t)
			var c Capture
			const session, root, first, next, path = "session", "root", "first", "next", "target.go"
			writeProjectFile(t, dir, path, "primary")
			writeProjectFile(t, dir, "sibling.go", "one")
			testutil.FailErr(t, "open", c.Open(ctx, store, session, first))
			c.RecordPath(ctx, store, session, root, "sibling.go")
			if scenario == "delayed" {
				c.RecordPath(ctx, store, session, root, path)
				writeProjectFile(t, dir, path, "before proposal")
			}
			writeProjectFile(t, dir, "sibling.go", "two")
			testutil.FailErr(t, "later", c.Open(ctx, store, session, next))
			c.RecordPath(ctx, store, session, root, "sibling.go")
			writeProjectFile(t, dir, "sibling.go", "three")
			ids := []string{first, next}
			target, project := dir, root
			switch scenario {
			case "retired":
				c.DropAnchors(ctx, store, session, []string{first})
			case "missing-later":
				ids[1] = "missing"
			case "same-path":
				c.RecordPath(ctx, store, session, root, path)
			case "primary-namesake":
				target, project = t.TempDir(), "peer"
				writeProjectFile(t, target, path, "different")
			}
			err := c.CaptureReviewed(ctx, store, session, ids, project, target, []string{path})
			if scenario == "retired" || scenario == "same-path" || scenario == "missing-later" {
				if err == nil {
					t.Fatal("stale review admitted")
				}
				return
			}
			testutil.FailErr(t, "capture approved turn", err)
			bound, err := store.Load(ctx, session, first)
			testutil.FailErr(t, "load origin", err)
			newer, err := store.Load(ctx, session, next)
			testutil.FailErr(t, "load later", err)
			sibKey := entryKey(root, "sibling.go")
			pathKey := entryKey(root, path)
			if bound.Paths[sibKey].SHA256 != sourceblob.ContentSHA([]byte("one")) || newer.Paths[sibKey].SHA256 != sourceblob.ContentSHA([]byte("two")) {
				t.Fatal("lost unrelated checkpoint")
			}
			if _, ok := newer.Paths[pathKey]; ok {
				t.Fatal("recorded on newer turn")
			}
			entry, ok := bound.Paths[pathKey]
			if scenario == "primary-namesake" {
				if ok {
					t.Fatal("captured a primary namesake")
				}
			} else if !ok || entry.SHA256 != sourceblob.ContentSHA([]byte("primary")) || entry.RootID != root {
				t.Fatal("lost original first touch")
			}
			if scenario == "failed" && !checkpointPathUnchanged(dir, path, entry) {
				t.Fatal("failed apply left phantom changes")
			}
			writeProjectFile(t, dir, "late.go", "newer work")
			c.RecordPath(ctx, store, session, root, "late.go")
			newer, err = store.Load(ctx, session, next)
			testutil.FailErr(t, "read ordinary capture", err)
			if newer.Paths[entryKey(root, "late.go")].SHA256 != sourceblob.ContentSHA([]byte("newer work")) {
				t.Fatal("ordinary recorder switched turns")
			}
		})
	}
}
