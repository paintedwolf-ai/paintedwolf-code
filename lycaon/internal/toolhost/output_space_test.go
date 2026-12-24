package toolhost

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Whoever looks through the folder is told what it no longer holds; who reads
// one file that is there is not.
func TestListingsStateHowManyFilesWereRemoved(t *testing.T) {
	const size, results, fits = 1 << 10, 7, 3
	for name, tc := range map[string]struct {
		source  string
		removed int
	}{
		"host glob":           {`for f in "$output"/results/*/body.json; do echo "$f"; done`, results - fits},
		"host cat of a glob":  {`cat "$output"/results/*/body.json`, results - fits},
		"host find":           {`find "$output/results" -type f`, results - fits},
		"host search":         {`rg -l marker "$output/results"`, results - fits},
		"host list elsewhere": {`cd "$output/results" && ls -R .`, results - fits},
		"host list of jobs":   {`ls "$output"/jobs 2>/dev/null || true`, 0},
		"host read":           {`cat "$output/KEPT"`, 0},
		"started walk":        {`external -- /usr/bin/find "$output/results" -type f`, results - fits},
		"started with label":  {`external -- /bin/sh -c 'cat "$1"/results/*/body.json' sh "$output"`, results - fits},
		"started read":        {`external -- /bin/cat "$output/KEPT"`, 0},
		"started on a gone":   {`external -- /bin/cat "$output/GONE" || true`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newComposedProgramFixture(t)
			dataDir := t.TempDir()
			views := outputviews.New(f.Database, dataDir, fits*size, nil)
			out := &tools.ToolInvocationOut{}
			f.Context = func(_ string, tc *tools.ToolContext) {
				tc.Host.SessionOutputViews = views
				tc.Effects.Out = out
			}
			var first, last outputviews.View
			for i := range results {
				line := fmt.Sprintf("marker-%d\n", i)
				nextModelStep(t, f)
				view, _ := publishTestView(t, f, views, dataDir, fmt.Sprintf("space-%d", i), line+strings.Repeat("x", size-len(line)))
				if i == 0 {
					first = view
				}
				last = view
			}
			if got := len(outputBodies(t, f.OutputDir)); got != fits {
				t.Fatalf("%d files are left, want %d", got, fits)
			}
			raw, err := f.Call(t, t.Context(), strings.NewReplacer("KEPT", last.RelPath, "GONE", first.RelPath).Replace(tc.source))
			testutil.FailErr(t, "run", err)
			if outcome := decodeProgramOutcome(t, raw); outcome.Status != 0 {
				t.Fatalf("status %d, stderr %q", outcome.Status, outcome.Stderr)
			}
			removed, err := views.CountReleased(t.Context(), f.Session, out.Facts.OutputFolders)
			testutil.FailErr(t, "count", err)
			if removed != tc.removed {
				t.Fatalf("%d removed files under %q, want %d", removed, out.Facts.OutputFolders, tc.removed)
			}
		})
	}
}

// nextModelStep appends a model step that calls a tool.
func nextModelStep(t *testing.T, f *programtest.Fixture) {
	t.Helper()
	testutil.FailErr(t, "append model step", store.NewSQL(f.Database).Transcript.AppendMessages(t.Context(), f.Session, api.Message{
		Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "true"}}},
	}))
}

// A copy in the next call finds a large result in a full session, also after
// another result of the same step and beside a growing job.
func TestCopyRightAfterTheCallFindsTheResult(t *testing.T) {
	const limit = 1 << 20
	f := newComposedProgramFixture(t)
	dataDir := t.TempDir()
	views := outputviews.New(f.Database, dataDir, limit, nil)
	f.Context = func(_ string, tc *tools.ToolContext) { tc.Host.SessionOutputViews = views }
	for i := range 8 {
		nextModelStep(t, f)
		publishTestView(t, f, views, dataDir, fmt.Sprintf("older-%d", i), strings.Repeat(string(rune('a'+i)), limit/8))
	}
	nextModelStep(t, f)
	body := strings.Repeat("R", limit/2)
	made, _ := publishTestView(t, f, views, dataDir, "made", body)
	publishTestView(t, f, views, dataDir, "same-step", strings.Repeat("S", limit/4))
	nextModelStep(t, f)
	_, err := views.ReserveLive(t.Context(), f.Session, "job", f.OutputDir, limit)
	testutil.FailErr(t, "grow a job", err)
	raw, err := f.Call(t, t.Context(), `cp "$output/`+made.RelPath+`" "$scratch/kept.txt"`)
	testutil.FailErr(t, "copy", err)
	if outcome := decodeProgramOutcome(t, raw); outcome.Status != 0 {
		t.Fatalf("status %d, stderr %q", outcome.Status, outcome.Stderr)
	}
	kept, err := os.ReadFile(filepath.Join(f.ScratchDir, "kept.txt"))
	testutil.FailErr(t, "read the copy", err)
	if string(kept) != body {
		t.Fatalf("copied %d bytes, want the %d of the result", len(kept), len(body))
	}
}

// A guest that lists the folder leaves the same fact as a host listing.
func TestPythonListingsStateRemovedFiles(t *testing.T) {
	svc := bundledPythonService(t)
	const size, results, fits = 1 << 10, 5, 2
	f := newComposedProgramFixture(t)
	dataDir := t.TempDir()
	views := outputviews.New(f.Database, dataDir, fits*size, nil)
	runner := &portablePythonRunner{boundary: f.Boundary}
	runner.SetService(svc)
	out := &tools.ToolInvocationOut{}
	f.Context = func(_ string, tc *tools.ToolContext) {
		tc.Host.SessionOutputViews = views
		tc.Effects.Out = out
	}
	for i := range results {
		nextModelStep(t, f)
		publishTestView(t, f, views, dataDir, fmt.Sprintf("python-%d", i), strings.Repeat(string(rune('a'+i)), size))
	}
	raw, err := f.Invoke(t, t.Context(), "python", map[string]any{
		"code": `import os; print(len(os.listdir(os.environ["output"] + "/results")))`,
	}, runner.Run)
	testutil.FailErr(t, "list from Python", err)
	removed, err := views.CountReleased(t.Context(), f.Session, out.Facts.OutputFolders)
	testutil.FailErr(t, "count", err)
	if removed != results-fits {
		t.Fatalf("%d removed files under %q, want %d; guest said %s", removed, out.Facts.OutputFolders, results-fits, raw)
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
