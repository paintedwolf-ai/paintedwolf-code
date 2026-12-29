package sourcecatalog

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPresentationPagerSharesBoundsAndDiscardsReleasedState(t *testing.T) {
	c := New()
	first, releaseFirst, err := c.Directories.acquirePresentation(t.Context())
	testutil.FailErr(t, "open presentation pager", err)
	defer releaseFirst()
	second, releaseSecond, err := c.Directories.acquirePresentation(t.Context())
	testutil.FailErr(t, "join presentation pager", err)
	defer releaseSecond()
	if first != second {
		t.Fatal("presenters allocated separate pagers")
	}
	_, err = first.ExecContext(t.Context(), `INSERT INTO tree_overlay_nodes(projection,path,parent,depth,directory) VALUES('retained','a','.',0,0)`)
	testutil.FailErr(t, "record retained presentation", err)
	releaseFirst()
	var count int
	testutil.FailErr(t, "read independently retained data", second.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM tree_overlay_nodes`).Scan(&count))
	if count != 1 {
		t.Fatalf("retained rows=%d", count)
	}
	releaseSecond()
	third, releaseThird, err := c.Directories.acquirePresentation(t.Context())
	testutil.FailErr(t, "open fresh presentation pager", err)
	defer releaseThird()
	testutil.FailErr(t, "verify no orphaned data", third.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM tree_overlay_nodes`).Scan(&count))
	if count != 0 {
		t.Fatalf("orphaned rows=%d", count)
	}
	_, err = third.ExecContext(t.Context(), `PRAGMA max_page_count=64`)
	testutil.FailErr(t, "lower scratch capacity", err)
	_, err = third.ExecContext(t.Context(), `INSERT INTO tree_overlay_nodes(projection,path,parent,depth,directory) VALUES('large',zeroblob(1048576),'.',0,0)`)
	if !errors.Is(err, pagedview.ErrBudget) && !pagedview.StorageFull(err) {
		t.Fatalf("disk ceiling error=%v", err)
	}
}

func TestTreeOverlayPropagatesPagerStorageFull(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	catalog := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.WithoutCancel(t.Context()))) })
	overlay, err := catalog.Directories.NewTreeOverlay(t.Context(), "project", Root{ID: "root", Path: t.TempDir()})
	testutil.FailErr(t, "create overlay", err)
	defer overlay.Close()
	_, err = overlay.db.ExecContext(t.Context(), `PRAGMA max_page_count=64`)
	testutil.FailErr(t, "lower overlay capacity", err)
	err = overlay.Add(t.Context(), []OverlayNode{{Path: strings.Repeat("a", 1<<20), Parent: "."}})
	if !pagedview.StorageFull(err) {
		t.Fatalf("overlay storage ceiling error=%v", err)
	}
}
