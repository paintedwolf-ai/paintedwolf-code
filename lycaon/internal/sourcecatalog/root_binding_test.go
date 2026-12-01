package sourcecatalog

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRetiringBindingIsScopedToAttachment(t *testing.T) {
	c := New().Trees
	c.treeDir = t.TempDir()
	root := Root{ID: "root", Path: t.TempDir()}
	first, err := c.indexStore(t.Context(), "departing", root)
	testutil.FailErr(t, "open departure", err)
	survivor, err := c.indexStore(t.Context(), "staying", root)
	testutil.FailErr(t, "open survivor", err)
	release, err := c.FenceBindings(t.Context(), "departing", []string{root.Path})
	testutil.FailErr(t, "fence binding", err)
	if _, err := c.indexStore(t.Context(), "departing", root); !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("fenced binding admitted new work: %v", err)
	}
	if _, err := first.retainGeneration(0, true); !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("stale store admitted new pin: %v", err)
	}
	testutil.FailErr(t, "recheck reattached root", c.ReleaseUnattachedRoot(t.Context(), root.Path, func(context.Context, string) (bool, error) { return true, nil }))
	active, err := c.indexStore(t.Context(), "staying", root)
	testutil.FailErr(t, "shared active binding", err)
	if active != survivor {
		t.Fatal("shared store was retired")
	}
	release()
	release()
	replacement, err := c.indexStore(t.Context(), "departing", root)
	testutil.FailErr(t, "restore aborted binding", err)
	if replacement == first {
		t.Fatal("old incarnation reused")
	}
}
