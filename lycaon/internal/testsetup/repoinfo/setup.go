// Package repotest creates repository providers with test-scoped resources.
package repotest

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// NewProvider releases analysis workers and catalog connections at cleanup.
func NewProvider(t testing.TB) repoinfo.Provider {
	t.Helper()
	catalog := sourcecatalog.New()
	provider := repoinfo.NewProvider(catalog.Trees, func(_ context.Context, path string) (repoinfo.CatalogRoot, bool, error) {
		root, err := filepath.Abs(path)
		return repoinfo.CatalogRoot{ProjectID: root, RootID: root}, err == nil, err
	}, "", nil)
	t.Cleanup(func() {
		testutil.FailErr(t, "close repository provider", provider.Close())
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		testutil.FailErr(t, "drain repository catalog", catalog.Drain(ctx))
	})
	return provider
}

var errBriefStalled = errors.New("repository brief is unsettled and no background work can settle it")

// AwaitBrief waits for a settled summary, accepting recorded omissions. It
// joins the provider's scheduled work rather than polling, is bounded only by
// the test deadline, and fails at once if an unsettled brief has no work that
// could settle it.
func AwaitBrief(t testing.TB, p repoinfo.Provider, projectDir string) *repoinfo.Brief {
	t.Helper()
	ctx := t.Context()
	if bounded, ok := t.(interface{ Deadline() (time.Time, bool) }); ok {
		if deadline, ok := bounded.Deadline(); ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
		}
	}
	brief, err := awaitBrief(ctx, p, projectDir)
	if err != nil {
		t.Fatal(err)
	}
	return brief
}

func awaitBrief(ctx context.Context, p repoinfo.Provider, projectDir string) (*repoinfo.Brief, error) {
	p.Warm(projectDir)
	for {
		idle, epoch := !p.Busy(), p.Epoch()
		brief, err := p.Brief(ctx, projectDir)
		if err != nil {
			return nil, fmt.Errorf("read the repository brief for %s: %w", projectDir, err)
		}
		if repoinfo.Settled(brief) {
			return brief, nil
		}
		if idle && !p.Busy() && p.Epoch() == epoch {
			return nil, fmt.Errorf("%w for %s before measurement pacing allows: %+v", errBriefStalled, projectDir, *brief)
		}
		if err := p.Wait(ctx); err != nil {
			return nil, fmt.Errorf("the repository brief for %s did not settle: %w; last brief %+v", projectDir, err, *brief)
		}
	}
}

// BriefTextBytes counts the text rendered by the board's per-root layout renderer.
func BriefTextBytes(roots []api.BoardOrientationRoot) int {
	total := 0
	for _, root := range roots {
		total += len(strings.Join(packboard.RepoOrientationLines(root.Brief), "\n"))
	}
	return total
}
