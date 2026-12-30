package survey

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
)

type memorySource struct {
	id      graph.Identity
	content map[string]string
}

func (v memorySource) Identity() graph.Identity           { return v.id }
func (v memorySource) Validate(ctx context.Context) error { return ctx.Err() }
func (v memorySource) PythonPackageMarker(_ context.Context, dir string) (graph.PackageMarker, error) {
	if _, ok := v.content[dir+"/__init__.py"]; ok {
		return graph.PackageMarkerPresent, nil
	}
	return graph.PackageMarkerAbsent, nil
}
func (v memorySource) Files(ctx context.Context, reads graph.Reads) ([]graph.File, error) {
	var files []graph.File
	for path, text := range v.content {
		files = append(files, databaseFile(ctx, path, text))
	}
	return files, ctx.Err()
}
func (v memorySource) Read(ctx context.Context, f graph.File) ([]byte, error) {
	return []byte(v.content[f.Path]), ctx.Err()
}

func TestDatabaseScopedRelationParity(t *testing.T) {
	root := t.TempDir()
	content := map[string]string{"app.py": "from lib import price as p\ndef total(): return p(42)\n", "lib.py": "def price(count): return count+1\n"}
	write := func(name, text string) {
		testutil.FailErr(t, "fixture", os.WriteFile(filepath.Join(root, name), []byte(text), 0600))
	}
	for name, text := range content {
		write(name, text)
	}
	write(".gitignore", "excluded.py\n")
	write("excluded.py", "def price(n): return -1\n")
	write(".hidden.py", "def price(n): return 0\n")
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	view, disk, authority := scopedSource(t, root, tc)
	cache := graph.NewCacheWithBudget(nil)
	defer cache.Close()
	memory := graph.NewSourceWithBudget(cache, memorySource{view.Identity(), content}, sourceparse.New(), nil)
	defer memory.Close()
	for i, tables := range [][]string{{"files", "definitions"}, {"nodes", "calls", "refs", "imports", "edges", "arguments", "parameters", "returns"}, {"calls", "nodes"}} {
		expected, err := memory.Load(t.Context(), tables)
		testutil.FailErr(t, "memory source", err)
		got, err := disk.Load(t.Context(), tables)
		testutil.FailErr(t, "scoped source", err)
		if !reflect.DeepEqual(got, expected) {
			t.Fatalf("different relations %v: disk=%+v memory=%+v", tables, got, expected)
		}
		if i == 0 {
			// Later reads must use the original revision even after a disk rewrite.
			write("lib.py", "def discount(): return -1\n")
		} else if rows := got.Tables["calls"]; len(rows) != 1 || rows[0][1] != "lib.price" {
			t.Fatalf("mixed generations: %v", rows)
		}
	}
	authority.Authority = "replaced"
	if result, err := disk.Load(t.Context(), []string{"calls"}); !errors.Is(err, workspace.ErrStale) || result.ID != "" || len(result.Tables) > 0 {
		t.Fatalf("served revoked evidence %+v %v", result, err)
	}
	authority.Visible = false
	if _, err := disk.Load(t.Context(), []string{"snapshot"}); !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("read a root hidden since its capture: %v", err)
	}
}

func TestDraftDependencyRebindsAfterMissAndEviction(t *testing.T) {
	for _, siblings := range []int{0, 32} {
		t.Run(fmt.Sprint(siblings), func(t *testing.T) {
			root := t.TempDir()
			content := map[string]string{"app.py": "from lib import price as p\ndef total(): return p(42)\n"}
			for i := range siblings {
				content[fmt.Sprintf("unrelated%02d.py", i)] = "def price(n): return -1\n"
			}
			for path, text := range content {
				testutil.FailErr(t, "publish fixture", os.WriteFile(filepath.Join(root, path), []byte(text), 0600))
			}
			tc := testfixture.Context(root)
			tc.Identity.ProjectID = "p"
			docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{}}
			tc.Source.EditorDocuments = docs
			blank, _, _ := scopedSource(t, root, tc)
			p := sourceparse.New()
			cache := graph.NewCacheWithBudget(nil)
			defer func() { cache.Close() }()
			const valid = "def price(n): return n+1\n"
			for i, step := range []struct {
				text    string
				matches int
				work    int
				evict   bool
			}{
				{"", 0, len(content), false},
				{valid, 1, 1, false},
				{valid + valid, 0, 1, false},
				{valid, 1, 0, false},
				{"", 0, 0, false},
				{valid, 1, 0, false},
				{valid, 1, len(content) + 1, true},
				{valid, 1, 0, false},
			} {
				if step.evict {
					cache.Close()
					if cache.Stats().Bytes != 0 {
						t.Fatal("closed cache retained a draft")
					}
					cache = graph.NewCacheWithBudget(nil)
				}
				if step.text == "" {
					delete(docs.drafts, "lib.py")
					delete(content, "lib.py")
				} else {
					docs.drafts["lib.py"] = tools.EditorDocumentText{ID: "draft", Path: "lib.py", RootID: "r1", Revision: int64(i + 1), Text: step.text, Dirty: true, Absent: true}
					content["lib.py"] = step.text
				}
				// Each new invocation sees a new inventory. Only immutable syntax is shared.
				view := *blank
				view.IdentityValue.SnapshotID = fmt.Sprint(i)
				var parses tsparsetest.Counter
				ctx := parses.Count(t.Context())
				src := graph.NewSourceWithBudget(cache, &view, p, nil)
				got, err := src.Load(ctx, []string{"calls"})
				src.Close()
				view.Close()
				testutil.FailErr(t, "load draft", err)
				fresh := graph.NewCacheWithBudget(nil)
				reference := graph.NewSourceWithBudget(fresh, memorySource{view.Identity(), content}, sourceparse.New(), nil)
				expected, err := reference.Load(t.Context(), []string{"calls"})
				reference.Close()
				fresh.Close()
				testutil.FailErr(t, "cold reference", err)
				calls := got.Tables["calls"]
				if len(calls) != step.matches || len(calls) > 0 && (calls[0][0] != "app.total" || calls[0][1] != "lib.price") || !reflect.DeepEqual(got, expected) || int(parses.Load()) != step.work {
					t.Fatalf("step %d: calls=%v expected=%v parses=%d want=%d stats=%+v", i, calls, expected.Tables["calls"], parses.Load(), step.work, cache.Stats())
				}
				t.Logf("step=%d new parses=%d calls=%d stats=%+v", i, step.work, len(calls), cache.Stats())
			}
		})
	}
}
