package search

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/pathreads/pathreadstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// An indexed search skips files that cannot match, and its result depends on
// them all the same.
func TestARecordOfReadsKnowsEveryChangeThatAltersTheResult(t *testing.T) {
	for _, argv := range [][]string{
		{"grep", "needle", "docs/a.txt"},
		{"grep", "needle", "docs/a.txt", "missing.txt"},
		{"grep", "-rn", "needle", "docs"},
		{"grep", "-rl", "needle", "."},
		{"rg", "needle"},
		{"rg", "-l", "needle", "docs"},
		{"rg", "-c", "alpha"},
		{"find", "docs"},
		{"find", "docs", "-type", "f", "-size", "+1c"},
		{"find", "docs", "-perm", "-100"},
		{"find", ".", "-name", "*.txt"},
		{"tree", "docs"},
		{"tree", "--gitignore"},
	} {
		for _, indexed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, indexed %t", strings.Join(argv, " "), indexed), func(t *testing.T) {
				pathreadstest.Check(t, func(t *testing.T) (string, func(context.Context) string) {
					h := newHarness(t, pathreadstest.Files())
					if indexed {
						withIndex, catalog, _ := indexedHarness(t, pathreadstest.Files())
						h = withIndex
						h.owners.Catalog = catalog
					}
					return h.root, func(ctx context.Context) string {
						paths, err := projectpaths.NewProgramPaths(ctx, h.boundary, h.tc, h.cwd)
						testutil.FailErr(t, "bind program cwd", err)
						var stdout, stderr bytes.Buffer
						result, err := invokeSearch(h.owners, ctx, h.tc, paths, h.dispatch, requestFor(h, argv...), commandprogram.Streams{Input: commandprogram.NullInput(), Output: &stdout, Error: &stderr})
						return fmt.Sprintf("%d %v\n%s\n%s", result.Status, err, stdout.String(), stderr.String())
					}
				})
			})
		}
	}
}
