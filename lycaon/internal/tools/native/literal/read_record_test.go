package literal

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

func TestARecordOfReadsKnowsEveryChangeThatAltersTheResult(t *testing.T) {
	for _, argv := range [][]string{
		{"cat", "docs/a.txt"},
		{"cat", "docs/a.txt", "missing.txt"},
		{"cat", pathreadstest.Link},
		{"wc", "-l", "docs/a.txt"},
		{"cmp", "docs/a.txt", "other/a.txt"},
		{"diff", "docs/b.txt", "other/b.txt"},
		{"diff", "-r", "docs", "other"},
		{"ls"},
		{"ls", "-l", "docs"},
		{"ls", "-ld", "docs"},
		{"ls", "-R", "docs"},
		{"du", "-a", "docs"},
		{"stat", "-c", "%n %s %a %Y", "docs/a.txt"},
		{"stat", "-c", "%N %s %a %Y", pathreadstest.Link},
		{"file", "docs/a.txt"},
		{"sha256sum", "docs/a.txt", pathreadstest.Link},
	} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			pathreadstest.Check(t, func(t *testing.T) (string, func(context.Context) string) {
				h := newHarness(t, pathreadstest.Files())
				return h.root, func(ctx context.Context) string {
					paths, err := projectpaths.NewProgramPaths(ctx, h.boundary, h.tc, h.cwd)
					testutil.FailErr(t, "bind program cwd", err)
					var stdout mappingBuffer
					var stderr bytes.Buffer
					result, err := h.owners.Invoke(ctx, h.tc, paths, requestFor(h, argv...), commandprogram.Streams{Input: commandprogram.NullInput(), Output: &stdout, Error: &stderr})
					return fmt.Sprintf("%d %v\n%s\n%s", result.Status, err, stdout.String(), stderr.String())
				}
			})
		})
	}
}
