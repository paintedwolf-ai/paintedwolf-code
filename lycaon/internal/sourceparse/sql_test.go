package sourceparse

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	area "github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	ts "github.com/odvcencio/gotreesitter"
)

type inventory struct{ area.Inventory }

func (r inventory) WithInventory(_ context.Context, fn func(area.Inventory) error) error {
	return fn(r.Inventory)
}

type command struct {
	base       workspace
	baseReads  int
	incomplete bool
	p          *Parser
	parses     atomic.Uint64
	cache      *graph.Cache
	bytes      atomic.Int64
	broker     shell.Broker
	generation int
}

// context counts the parses run for this command's statements.
func (c *command) context(t *testing.T) context.Context {
	return tsparse.WithParseObserver(t.Context(), func(*ts.Language, []byte) { c.parses.Add(1) })
}

func (c *command) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	if n < 0 || root == "" {
		return nil, graph.ErrLimit
	}
	if c.bytes.Add(n) > 64<<20 {
		c.bytes.Add(-n)
		return nil, graph.ErrLimit
	}
	return func() { c.bytes.Add(-n) }, nil
}

type leased struct {
	workspace
	key        string
	generation int
}

func (l leased) Identity() graph.Identity {
	id := l.workspace.Identity()
	id.RootID = l.key
	id.SnapshotID = fmt.Sprint(l.generation)
	return id
}

func managed(t *testing.T, w workspace) *command {
	t.Helper()
	return managedRoots(t, w, nil)
}
func managedRoots(t *testing.T, w, peer workspace) *command {
	t.Helper()
	c := &command{p: New()}
	retained := &command{}
	c.cache = graph.NewCacheWithBudget(retained)
	r := inventory{area.Inventory{Scope: area.Scope{Project: "app", Session: "session", Actor: "owner"}, Roots: []area.Root{{ID: "fixture", Label: "sample", Visible: true, Authority: "visible"}}}}
	if peer != nil {
		r.Roots = append(r.Roots, area.Root{ID: "dependency", Label: "Peer's", Visible: true, Authority: "visible"})
	}
	dir := t.TempDir()
	before := directoryState(t, dir)
	directory := area.NewDirectory(filepath.Join(dir, "private"), func() error { t.Error("attempted persistence"); return graph.ErrRevoked })
	t.Cleanup(func() { testutil.FailErr(t, "release directory", directory.Close()) })
	f, err := directory.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture inventory", err)
	c.broker, err = f.StoredBroker("/db", false, func(ctx context.Context, key, id string) (relation.Source, io.Closer, error) {
		source := w
		if id == "dependency" {
			source = peer
		}
		src := graph.NewSourceWithBudget(c.cache, historyFixture{leased{source, key, c.generation}, c}, c.p, c)
		return src, src, nil
	})
	testutil.FailErr(t, "workspace broker", err)
	t.Cleanup(func() {
		for _, entry := range f.Entries() {
			c.cache.Revoke(entry.Key)
		}
		if after := directoryState(t, dir); before != after {
			t.Errorf("read-only query modified private storage: before=%s after=%s", before, after)
		}
		if b := c.bytes.Load() + retained.bytes.Load(); b != 0 {
			t.Errorf("%d charged bytes after closing SQL and graph", b)
		}
	})
	return c
}
func (c *command) query(t *testing.T, sql string, status int) string {
	t.Helper()
	c.generation++
	var out, stderr bytes.Buffer
	res, err := shell.Run(c.context(t), shell.Invocation{Args: []string{"/db/sample.db", sql}, Stdout: &out, Stderr: &stderr, Broker: c.broker, Budget: c, OperationID: fmt.Sprint(c.generation)})
	if err != nil || res.Status != status || res.Partial() != (status == 3) {
		t.Fatalf("SQL %s: status %d partial=%t, want %d; err=%v stderr=%s", sql, res.Status, res.Partial(), status, err, &stderr)
	}
	return out.String()
}

func TestManagedDependenciesRefresh(t *testing.T) {
	w := workspace{"a.py": "from b import f as h\ndef g():\n    return h()\n", "b.py": "def f(): return 1\n"}
	c := managed(t, w)
	const query = "SELECT caller,callee,path,line,col,returned FROM calls;"
	const hit = "a.g|b.f|a.py|3|12|1\n"
	for _, step := range []struct {
		source, want   string
		status, parses int
	}{
		{"def f(): return 1\n", hit, 0, 2},
		{"def f(): return 1\n", hit, 0, 2},
		{"def other(): return 1\n", "", 3, 3},
		{"def f(): return 1\ndef f(): return 2\n", "", 3, 4},
		{"def f(: pass\n", "", 3, 5},
		{"def f(): return 1\n", hit, 0, 5},
	} {
		w["b.py"] = step.source
		got := c.query(t, query, step.status)
		if got != step.want || int(c.parses.Load()) != step.parses {
			t.Errorf("got %q (%d parses), want %q (%d parses)", got, c.parses.Load(), step.want, step.parses)
		}
		if fresh := managed(t, w).query(t, query, step.status); fresh != got {
			t.Errorf("stale result %q versus %q", got, fresh)
		}
	}
}

func TestCapabilityMatrixAndOriginalSpans(t *testing.T) {
	w := workspace{}
	for _, s := range grammar.Samples {
		w[s.Lang+"/"+s.Path] = s.Text
	}
	c := managed(t, w)
	objects, err := schema.Objects()
	testutil.FailErr(t, "derive graph tables", err)
	required := map[string]bool{}
	for _, o := range objects {
		if o.Kind != schema.Graph {
			continue
		}
		switch o.Name {
		case "snapshot", "capabilities", "files", "coverage", "diagnostics", "comparison", "changes", "base_calls", "definition_pairs", "changed_values":
			continue
		}
		for _, lang := range filekind.SupportedLanguages() {
			required[lang+"|"+o.Name] = true
		}
	}
	rows := c.query(t, "SELECT lang,relation,construct,support FROM capabilities;", 0)
	for row := range strings.Lines(rows) {
		fields := strings.Split(strings.TrimSpace(row), "|")
		if len(fields) != 4 || fields[2] == "" || fields[3] == "" {
			t.Fatalf("invalid capability %q", row)
		}
		key := fields[0] + "|" + fields[1]
		if !required[key] {
			t.Fatalf("orphan or duplicate %q", row)
		}
		delete(required, key)
	}
	if len(required) != 0 || c.parses.Load() != 0 {
		t.Fatalf("uncovered=%v, metadata parsed %d trees", required, c.parses.Load())
	}
	want := map[string]bool{}
	for _, s := range grammar.Samples {
		witness, ok := grammar.Spans[s.Lang]
		start := strings.LastIndex(s.Text, witness.Text)
		if !ok || start < 0 {
			t.Fatalf("missing independent span for %s", s.Lang)
		}
		want[fmt.Sprintf("%s|%s/%s|%s|%d|%d", s.Lang, s.Lang, s.Path, witness.Kind, start, start+len(witness.Text))] = true
	}
	if len(grammar.Spans) != len(want) {
		t.Fatal("orphan or duplicate span")
	}
	for range 2 {
		rows := c.query(t, "SELECT lang,path,kind,start_byte,end_byte FROM nodes;", 0)
		seen := map[string]int{}
		for row := range strings.Lines(rows) {
			seen[strings.TrimSpace(row)]++
		}
		for expected := range want {
			if seen[expected] != 1 {
				t.Errorf("%q found %d times", expected, seen[expected])
			}
		}
		if int(c.parses.Load()) != len(grammar.Samples)+len(embeddedSpans) {
			t.Fatalf("parses=%d files=%d", c.parses.Load(), len(grammar.Samples))
		}
	}
}

func directoryState(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "list broker storage", err)
	var state strings.Builder
	for _, e := range entries {
		contents, err := os.ReadFile(filepath.Join(dir, e.Name()))
		testutil.FailErr(t, "inspect private broker state", err)
		fmt.Fprintf(&state, "%s=%x\n", e.Name(), sha256.Sum256(contents))
	}
	return state.String()
}

func TestPathDemandThroughReadOnlyCommand(t *testing.T) {
	w := workspace{"a.py": "def f(): return 1\n", "A.py": "def other(): return 2\n", "unrelated.py": "def h(): return 3\n"}
	c := managed(t, w)
	for _, step := range []struct {
		sql, want string
		parses    uint64
	}{
		{"SELECT path FROM files WHERE path='a.py';", "a.py\n", 0},
		{"SELECT DISTINCT path FROM nodes WHERE path='missing.py';", "", 0},
		{"SELECT DISTINCT path FROM nodes WHERE path='a.py';", "a.py\n", 1},
		{"SELECT DISTINCT path FROM nodes WHERE path='a.py';", "a.py\n", 1},
		{"SELECT DISTINCT path FROM nodes WHERE path='a.py' COLLATE NOCASE ORDER BY path;", "A.py\na.py\n", 3},
		{"SELECT DISTINCT path FROM nodes ORDER BY path;", "A.py\na.py\nunrelated.py\n", 3},
	} {
		got := c.query(t, step.sql, 0)
		if got != step.want || c.parses.Load() != step.parses {
			t.Fatalf("%s yielded %q, parsed=%d", step.sql, got, c.parses.Load())
		}
	}
}

func TestDeclarationSummaryAcrossAllGrammars(t *testing.T) {
	w := workspace{}
	for _, s := range grammar.Samples {
		w[s.Lang+"/"+s.Path] = s.Text
	}
	c := managed(t, w)
	const projection = "SELECT path,name,qualified_name,kind,line,col,lang FROM definitions ORDER BY 1,2,3,4,5,6,7;"
	cold := c.query(t, projection, 3)
	initial := c.parses.Load()
	warm := c.query(t, projection, 3)
	if cold != warm || c.cache.Stats().DeclarationHits != uint64(len(grammar.Samples)) || c.parses.Load() != initial {
		t.Fatalf("inconsistent projection: cold=%q warm=%q stats=%+v", cold, warm, c.cache.Stats())
	}
	// Require exact generation-specific IDs both during enrichment and
	// when the enriched relations are materialized by the first statement.
	const missing = "SELECT count(*) FROM definitions d LEFT JOIN nodes n ON d.id=n.id WHERE n.id IS NULL OR n.path!=d.path OR n.line!=d.line OR n.col!=d.col;"
	if got := c.query(t, "SELECT count(DISTINCT path) FROM definitions; "+missing, 3); got != fmt.Sprintf("%d\n0\n", len(grammar.Samples)) || c.parses.Load() != initial {
		t.Fatalf("summary/enrichment disagreement: %q", got)
	}
	w["invalid.py"] = "def broken(: pass\n"
	for range 2 {
		if got := c.query(t, projection, 3); !strings.Contains(got, "invalid.py|") {
			t.Fatalf("lost recovered module: %q", got)
		}
	}
	if c.parses.Load() != initial+1 || c.cache.Stats().DeclarationHits != uint64(4*len(grammar.Samples)) {
		t.Fatalf("cached incomplete declarations or reparsed: %+v parses=%d", c.cache.Stats(), c.parses.Load())
	}
}

func TestSummaryFollowsVisibleDeclarations(t *testing.T) {
	w := workspace{"app/a.py": "class A:\n def f(self): return 1\n"}
	c := managed(t, w)
	const sql = "SELECT qualified_name FROM definitions WHERE kind='function' ORDER BY 1;"
	steps := []struct {
		path, text, want string
		parses           uint64
	}{
		{"app/b.py", "def g(): return 2\n", "app.a.A.f\napp.b.g\n", 2},
		{"app/a.py", "class B:\n def f(self): return 1\n", "app.a.B.f\napp.b.g\n", 3},
		{"app/b.py", "", "app.a.B.f\n", 3},
		{"app/a.py", "class A:\n def f(self): return 1\n", "app.a.A.f\n", 3},
		{"elsewhere/b.py", "def g(): return 2\n", "app.a.A.f\nelsewhere.b.g\n", 4},
	}
	for _, step := range steps {
		if step.text == "" {
			delete(w, step.path)
		} else {
			w[step.path] = step.text
		}
		for range 2 {
			if out := c.query(t, sql, 0); out != step.want || c.parses.Load() != step.parses {
				t.Fatalf("after changing %s got %q parses=%d want %q parses=%d", step.path, out, c.parses.Load(), step.want, step.parses)
			}
		}
	}
}

func TestContainmentAcrossEditedGrammars(t *testing.T) {
	w := workspace{"source.go": "package src\nfunc Caller(){ Callee() }\nfunc Callee(){}\n"}
	c := managed(t, w)
	for pass := range 2 {
		for _, s := range grammar.Samples {
			src := s.Text
			if pass != 0 {
				src += "\n"
				if s.Lang == "python" {
					src = "# π\n" + src
				}
			}
			w[s.Lang+"/"+s.Path] = src
		}
		for _, recursive := range []bool{false, true} {
			query, want := grammar.Containment(t, w, recursive)
			if got := c.query(t, query, 0); got != want {
				t.Fatalf("containment recursive=%t pass=%d got %q want %q", recursive, pass, got, want)
			}
			if got := int(c.parses.Load()); got != 1+(pass+1)*(len(grammar.Samples)+len(embeddedSpans)) {
				t.Fatalf("containment reread %d trees", got)
			}
		}
	}
}
