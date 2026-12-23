package toolhost

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// Listings and globs over a session whose oldest files made way are complete,
// for the host's own commands and for programs it starts.
func TestOutputFolderIsCompleteForListingsAndPrograms(t *testing.T) {
	const size, results, limit = 1 << 10, 7, 3 << 10
	for name, source := range map[string]string{
		"host glob":           `for f in "$output"/results/*/body.json; do echo "$f"; done`,
		"host cat of a glob":  `cat "$output"/results/*/body.json`,
		"host find":           `find "$output/results" -type f`,
		"host search":         `rg -l marker "$output/results"`,
		"host list elsewhere": `cd "$output/results" && ls -R .`,
		"started walk":        `external -- /usr/bin/find "$output/results" -type f`,
		"started with label":  `external -- /bin/sh -c 'cat "$1"/results/*/body.json' sh "$output"`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newComposedProgramFixture(t)
			dataDir := t.TempDir()
			views := outputviews.New(f.Database, dataDir, limit)
			f.Context = func(_ string, tc *tools.ToolContext) { tc.Host.SessionOutputViews = views }
			for i := range results {
				line := fmt.Sprintf("marker-%d\n", i)
				publishTestView(t, f, views, dataDir, fmt.Sprintf("space-%d", i), line+strings.Repeat("x", size-len(line)))
			}
			if got := len(outputBodies(t, f.OutputDir)); got >= results {
				t.Fatalf("all %d files are still there; nothing made way", got)
			}
			raw, err := f.Call(t, t.Context(), source)
			testutil.FailErr(t, "run", err)
			out := decodeProgramOutcome(t, raw)
			seen := strings.Count(out.Stdout, "body.json")
			if strings.Contains(out.Stdout, "marker-") {
				seen = strings.Count(out.Stdout, "marker-")
			}
			if out.Status != 0 || seen != results {
				t.Fatalf("status %d, %d of %d files, stderr %q, stdout %.400q", out.Status, seen, results, out.Stderr, out.Stdout)
			}
			if got := len(outputBodies(t, f.OutputDir)); got*size > limit {
				t.Fatalf("%d files stay after the program, limit %d bytes", got, limit)
			}
		})
	}
}

func outputBodies(t *testing.T, dir string) []string {
	t.Helper()
	var bodies []string
	testutil.FailErr(t, "walk output", filepath.WalkDir(filepath.Join(dir, "results"), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			bodies = append(bodies, path)
		}
		return err
	}))
	slices.Sort(bodies)
	return bodies
}
