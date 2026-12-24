package repomap_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// A file four times as long takes four times as many steps, whole or broken,
// and an ended request takes none.
func TestWalksVisitEachNodeOnce(t *testing.T) {
	for _, fx := range languageFixtures {
		for name, end := range map[string]string{"whole": "", "broken": "\nx = \"abc"} {
			t.Run(fx.lang+"/"+name, func(t *testing.T) {
				entry := filekind.Detect(t.Context(), filekind.DetectReq{Filename: fx.filename, HeadSample: []byte(fx.src), Mode: filekind.DepthDeep}).Grammar
				visits := func(ctx context.Context, copies int) map[string]int {
					text := strings.Repeat(fx.src, copies) + end
					tree, err := tsparse.Parse(t.Context(), entry.Language(), []byte(text), tsparse.Analysis)
					testutil.FailErr(t, "parse", err)
					defer tree.Release()
					return repomap.NodeVisits(ctx, *entry, tree)
				}
				short, long := visits(t.Context(), 16), visits(t.Context(), 64)
				for walk, count := range long {
					if limit := 5*short[walk] + 64; count > limit {
						t.Errorf("%s visits %d nodes, and %d in a file four times as long", walk, short[walk], count)
					}
				}
				ended, cancel := context.WithCancel(t.Context())
				cancel()
				for walk, count := range visits(ended, 16) {
					if count != 0 {
						t.Errorf("%s visits %d nodes after its request ended", walk, count)
					}
				}
			})
		}
	}
}
