package sourceparse

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

// prefixView wraps a workspace with PrefixInventory and PathInventory support
// and an optional MaxFiles cap so tests can exercise both complete and partial
// whole-root inventories.
type prefixView struct {
	workspace
	rootID   string
	snapID   string
	maxFiles int
	partial  bool
}

func (v prefixView) Identity() graph.Identity {
	id := v.workspace.Identity()
	if v.rootID != "" {
		id.RootID = v.rootID
	}
	if v.snapID != "" {
		id.SnapshotID = v.snapID
	}
	return id
}

func (v prefixView) Files(ctx context.Context, reads graph.Reads) ([]graph.File, error) {
	all, err := v.workspace.Files(ctx, reads)
	if err != nil {
		return nil, err
	}
	if v.maxFiles > 0 && len(all) > v.maxFiles {
		return all[:v.maxFiles], graph.ErrInventoryPartial
	}
	if v.partial {
		return all, graph.ErrInventoryPartial
	}
	return all, nil
}

func (v prefixView) FilesAt(ctx context.Context, reads graph.Reads, paths ...string) ([]graph.File, error) {
	all, err := v.workspace.Files(ctx, reads)
	if err != nil {
		return nil, err
	}
	return graph.SelectFiles(all, paths), nil
}

func (v prefixView) Lists(path string) bool {
	return v.workspace.Lists(path)
}

func (v prefixView) FilesUnder(ctx context.Context, reads graph.Reads, prefix string) ([]graph.File, error) {
	all, err := v.workspace.Files(ctx, reads)
	if err != nil {
		return nil, err
	}
	var matched []graph.File
	for _, f := range all {
		if relation.MatchesPrefix(f.Path, prefix) {
			matched = append(matched, f)
		}
	}
	if v.maxFiles > 0 && len(matched) > v.maxFiles {
		return matched[:v.maxFiles], graph.ErrInventoryPartial
	}
	return matched, nil
}

func filterRowsByPrefix(rows [][]any, pathCol int, prefix string) []string {
	var out []string
	for _, r := range rows {
		p, _ := r[pathCol].(string)
		if relation.MatchesPrefix(p, prefix) {
			parts := make([]string, len(r))
			for i, v := range r {
				parts[i] = fmt.Sprint(v)
			}
			out = append(out, strings.Join(parts, "|"))
		}
	}
	slices.Sort(out)
	return out
}

// With MaxFiles = N and 3N files in a/, b/, c/, path LIKE 'c/%' and path = 'c/...'
// return all rows under c/ identically before and after a full listing.
func TestPrefixBeyondWholeRootCapSQL(t *testing.T) {
	const capN = 4
	w := workspace{}
	for _, dir := range []string{"a", "b", "c"} {
		for i := range capN {
			w[fmt.Sprintf("%s/%02d.py", dir, i)] = fmt.Sprintf("def fn_%s_%d():\n    return %d\n", dir, i, i)
		}
	}

	const qPrefix = "SELECT path, name FROM definitions WHERE path LIKE 'c/%' ORDER BY 1,2;"
	const qExact = "SELECT path, name FROM definitions WHERE path = 'c/03.py' ORDER BY 1,2;"

	view := storedView(t, prefixView{workspace: w, maxFiles: capN})
	s := openSessionOver(t, capN, func(key string) graph.View { return view.at(key) })
	defer s.close()

	prefBefore := s.run(1<<40, qPrefix)
	prefAfter := s.run(1<<40, "SELECT count(*) FROM files;", qPrefix)
	if prefBefore.incomplete || len(prefBefore.rows) != capN*2 {
		t.Fatalf("prefix before full listing: incomplete=%v rows=%d (%v)", prefBefore.incomplete, len(prefBefore.rows), prefBefore.rows)
	}
	if !slices.Equal(prefAfter.rows, prefBefore.rows) {
		t.Fatalf("prefix after full listing differed: rows=%v want=%v", prefAfter.rows, prefBefore.rows)
	}

	exactBefore := s.run(1<<40, qExact)
	exactAfter := s.run(1<<40, "SELECT count(*) FROM files;", qExact)
	if exactBefore.incomplete || len(exactBefore.rows) != 2 {
		t.Fatalf("exact before full listing: incomplete=%v rows=%v", exactBefore.incomplete, exactBefore.rows)
	}
	if !slices.Equal(exactAfter.rows, exactBefore.rows) {
		t.Fatalf("exact after full listing differed: rows=%v want=%v", exactAfter.rows, exactBefore.rows)
	}
}

// at gives the view the identity of a statement.
func (v factView) at(key string) factView {
	v.rootID, v.snapID = key, "1"
	return v
}

// prefixesOf gives the paths, the folders with and without their last slash,
// and the start of each file name.
func prefixesOf(files workspace) []string {
	out := map[string]bool{}
	for file := range files {
		dir, base := path.Split(file)
		out[file], out[dir+base[:1]] = true, true
		for ; dir != ""; dir, _ = path.Split(strings.TrimSuffix(dir, "/")) {
			out[dir], out[strings.TrimSuffix(dir, "/")] = true, true
		}
	}
	return slices.Sorted(maps.Keys(out))
}

// A question about the files under a prefix has the rows that the whole table
// has for them, whatever lies outside it and whatever is wrong with a file. It
// analyzes no other file.
func TestPrefixHasTheRowsOfTheWholeTable(t *testing.T) {
	t.Parallel()
	tables := prefixTables(t)
	check := func(t *testing.T, view prefixView) {
		stored := storedView(t, view)
		cache, parser := graph.NewCacheWithBudget(nil), New()
		defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
		load := func(v graph.View, run func(*graph.Source) (relation.Snapshot, error)) map[string][][]any {
			src := graph.NewSourceWithBudget(cache, v, parser, nil)
			defer func() { testutil.FailErr(t, "close source", src.Close()) }()
			snap, err := run(src)
			testutil.FailErr(t, "load", err)
			return snap.Tables
		}
		for _, table := range tables {
			at := schemaCols(t, table)["path"]
			whole := load(view, func(s *graph.Source) (relation.Snapshot, error) { return s.Load(t.Context(), []string{table}) })[table]
			for _, prefix := range prefixesOf(view.workspace) {
				tables := load(stored, func(s *graph.Source) (relation.Snapshot, error) {
					return s.LoadPrefix(t.Context(), []string{table}, prefix)
				})
				if a, b := filterRowsByPrefix(whole, at, prefix), filterRowsByPrefix(tables[table], at, prefix); !slices.Equal(a, b) {
					t.Errorf("%s under %q:\n%s\nwant\n%s", table, prefix, strings.Join(b, "\n"), strings.Join(a, "\n"))
				}
				for _, row := range tables["coverage"] {
					if file, _ := row[0].(string); file != "" && !relation.MatchesPrefix(file, prefix) {
						t.Errorf("%s under %q analyzes %s", table, prefix, file)
					}
				}
			}
		}
	}
	projects := callProjects()
	for name, fx := range identityFixtures() {
		projects[name] = fx.files
	}
	for _, fx := range originRouteFixtures {
		if len(fx.competing) > 0 {
			files := maps.Clone(fx.files)
			maps.Copy(files, fx.competing)
			projects[fx.route+"/"+fx.lang+"/competing"] = files
		}
	}
	projects["oversized file outside"] = workspace{
		"src/app.py":  "from lib.util import helper\n\ndef run():\n    return helper()\n",
		"lib/util.py": "def helper():\n    return 1\n",
		"lib/big.py":  "def big():\n" + strings.Repeat("# padding\n", graph.MaxFileBytes/10+1),
	}
	for name, files := range projects {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			check(t, prefixView{workspace: files})
			check(t, prefixView{workspace: files, partial: true})
			if len(files) > 4 {
				return
			}
			for file, text := range files {
				broken := maps.Clone(files)
				broken[file] = text + "\n)(\n" + text
				check(t, prefixView{workspace: broken})
			}
		})
	}
}
