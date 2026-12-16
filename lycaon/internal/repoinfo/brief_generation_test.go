package repoinfo_test

import (
	"context"
	repotest "github.com/lycaon/lycaon/internal/testsetup/repoinfo"
	"github.com/lycaon/lycaon/internal/workcount"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBriefRevokesEmptyClaimWhenIndexGenerationAdvances(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	root := t.TempDir()
	catalog := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	provider := repoinfo.NewProvider(catalog.Trees, func(context.Context, string) (repoinfo.CatalogRoot, bool, error) {
		return repoinfo.CatalogRoot{ProjectID: "p", RootID: "r"}, true, nil
	}, "")
	t.Cleanup(func() { testutil.FailErr(t, "close provider", provider.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	initial, err := repotest.AwaitBrief(ctx, provider, root)
	testutil.FailErr(t, "measure empty repository", err)
	if !repoinfo.Current(initial) || initial.FileCount != 0 {
		t.Fatalf("initial brief: %+v", initial)
	}
	testutil.FailErr(t, "create source file", os.WriteFile(filepath.Join(root, "main.py"), []byte("print('hello')\n"), 0600))
	catalog.InvalidateRoot(root, "main.py")
	testutil.WaitFor(t, "the index is complete and idle", func() bool {
		status, err := catalog.Trees.IndexStatus(ctx, "p", sourcecatalog.Root{ID: "r", Path: root})
		return err == nil && status.Complete && !status.Refreshing && status.Revision != initial.Generation
	})
	brief, err := provider.Brief(ctx, root)
	testutil.FailErr(t, "read brief after index advance", err)
	if brief.Generation == initial.Generation && repoinfo.Current(brief) {
		t.Fatalf("older brief still presented as current: %+v", brief)
	}
	board := repoinfo.WireBrief(brief)
	if packboard.RepoKnownEmpty(board) {
		t.Fatalf("board still declares an empty workspace: %+v", board)
	}
	if initial.Partial || initial.Refreshing {
		t.Fatal("refresh state mutated the previously returned brief")
	}
}

type measuredBoardCatalog struct {
	*sourcecatalog.TreeStores
	admissions atomic.Int32
}

func (c *measuredBoardCatalog) IndexStatus(ctx context.Context, id string, root sourcecatalog.Root) (sourcecatalog.TreeStatus, error) {
	if workcount.OperationOf(ctx) == "getBoard" {
		c.admissions.Add(1)
	}
	return c.TreeStores.IndexStatus(ctx, id, root)
}

func TestBoardBriefRestartDoesNotAdmitCatalogOnRequest(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	root, cache := t.TempDir(), t.TempDir()
	resolve := func(context.Context, string) (repoinfo.CatalogRoot, bool, error) {
		return repoinfo.CatalogRoot{ProjectID: "p", RootID: "r"}, true, nil
	}
	ctx := workcount.Operation(t.Context(), "getBoard")
	for run := range 2 {
		catalog := sourcecatalog.New()
		index := &measuredBoardCatalog{TreeStores: catalog.Trees}
		provider := repoinfo.NewProvider(index, resolve, cache)
		initial, err := provider.Brief(ctx, root)
		testutil.FailErr(t, "initial board", err)
		if repoinfo.Current(initial) {
			t.Fatalf("run %d claimed completeness before measurement", run)
		}
		if run == 1 && !initial.Materialized {
			t.Fatal("restart lost persisted measurement")
		}
		testutil.FailErr(t, "finish background measurement", provider.Wait(ctx))
		settled, err := provider.Brief(ctx, root)
		testutil.FailErr(t, "settled board", err)
		if !repoinfo.Current(settled) || settled.FileCount != 0 || index.admissions.Load() != 0 {
			t.Fatalf("run %d brief=%+v foreground catalog admissions=%d", run, settled, index.admissions.Load())
		}
		testutil.FailErr(t, "close provider", provider.Close())
		testutil.FailErr(t, "drain catalog", catalog.Drain(t.Context()))
	}
}
