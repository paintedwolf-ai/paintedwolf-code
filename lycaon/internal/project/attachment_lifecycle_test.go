package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRemovalAndNestedRegistrationExcludeEachOther(t *testing.T) {
	base := t.TempDir()
	tree := filepath.Join(base, "project")
	child := filepath.Join(tree, "child")
	alias := filepath.Join(base, "alias")
	testutil.FailErr(t, "create descendant", os.MkdirAll(child, 0700))
	testutil.FailErr(t, "alias", os.Symlink(child, alias))
	for _, first := range []string{"removal", "registration"} {
		t.Run(first, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				one, two := LockAttachmentTrees, LockAttachmentPaths
				a, b := tree, alias
				if first == "registration" {
					one, two = two, one
					a, b = b, a
				}
				unlock, err := one(t.Context(), a)
				testutil.FailErr(t, "first", err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					release, err := two(ctx, b)
					if err == nil {
						release()
					}
					done <- err
				}()
				synctest.Wait()
				sibling, err := LockAttachmentPaths(ctx, tree+"-other")
				testutil.FailErr(t, "independent binding", err)
				sibling()
				cancel()
				err = <-done
				unlock()
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("overlapping claim crossed the lock: %v", err)
				}
				after, err := two(t.Context(), b)
				testutil.FailErr(t, "after release", err)
				after()
			})
		})
	}
}
