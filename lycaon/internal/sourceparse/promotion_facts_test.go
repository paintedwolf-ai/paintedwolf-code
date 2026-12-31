package sourceparse

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	area "github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Promotion renames a draft without changing its identity or bytes. Every
// declaration, call and syntax fact must survive under the new name with no
// reparse, and the draft name must stop resolving through either frame.
func TestDraftPromotionKeepsGraphFactsAndRetiresTheDraftName(t *testing.T) {
	w := workspace{}
	for _, s := range grammar.Samples {
		w[s.Lang+"/"+s.Path] = s.Text
	}
	c := &command{p: New()}
	retained := &command{}
	c.cache = graph.NewCacheWithBudget(retained)
	inv := inventory{area.Inventory{Scope: area.Scope{Project: "app", Session: "session", Actor: "owner"}, Roots: []area.Root{{ID: "fixture", Label: "Draft", Visible: true, Authority: "visible"}}}}
	directory := area.NewDirectory(filepath.Join(t.TempDir(), "private"), nil)
	defer func() { testutil.FailErr(t, "release directory", directory.Close()) }()
	capture := func() (area.Entry, shell.Broker) {
		f, err := directory.Capture(t.Context(), inv, inv.Scope)
		testutil.FailErr(t, "capture inventory", err)
		b, err := f.StoredBroker("/db", false, func(_ context.Context, key, _ string) (relation.Source, io.Closer, error) {
			src := graph.NewSourceWithBudget(c.cache, leased{w, key, c.generation}, c.p, c)
			return src, src, nil
		})
		testutil.FailErr(t, "workspace broker", err)
		return f.Entries()[0], b
	}
	draft, draftBroker := capture()
	before := factQueries(t, c, draftBroker, "/db/"+draft.Name, factQueryText)
	parses := c.parses.Load()
	inv.Roots[0].Label, inv.Roots[0].Authority = "SOC Tools", "moved"
	inv.Generation++
	promoted, promotedBroker := capture()
	if promoted.Key != draft.Key || promoted.Name == draft.Name || parses < uint64(len(w)) {
		t.Fatalf("promotion %v -> %v after %d parses", draft, promoted, parses)
	}
	after := factQueries(t, c, promotedBroker, "/db/"+promoted.Name, factQueryText)
	if !slices.Equal(before, after) || c.parses.Load() != parses {
		t.Fatalf("promotion changed facts (equal %t) or reparsed: %d -> %d", slices.Equal(before, after), parses, c.parses.Load())
	}
	for _, b := range []shell.Broker{draftBroker, promotedBroker} {
		r, err := shell.Run(c.context(t), shell.Invocation{Args: []string{"/db/" + draft.Name, "SELECT count(*) FROM definitions"}, Stdout: io.Discard, Stderr: io.Discard, Broker: b, Budget: c})
		if err == nil && r.Status == 0 {
			t.Fatal("retired draft name resolved")
		}
	}
	if c.parses.Load() != parses {
		t.Fatal("a refused name parsed source")
	}
	testutil.FailErr(t, "close cache", c.cache.Close())
	if b := c.bytes.Load() + retained.bytes.Load(); b != 0 {
		t.Fatalf("%d charged bytes after revocation", b)
	}
}

var factQueryText = []string{
	"SELECT path,name,qualified_name,kind,line,col,lang FROM definitions ORDER BY 1,2,3,4,5,6,7;",
	"SELECT path,line,col,caller,callee,returned FROM calls ORDER BY 1,2,3,4,5,6;",
	"SELECT lang,path,kind,start_byte,end_byte FROM nodes ORDER BY 1,2,3,4,5;",
}

// factQueries records each declaration, call and syntax projection with its
// status, so two runs compare completeness as well as rows.
func factQueries(t *testing.T, c *command, broker shell.Broker, operand string, queries []string) []string {
	t.Helper()
	var all []string
	for _, q := range queries {
		c.generation++
		var out, stderr bytes.Buffer
		res, err := shell.Run(c.context(t), shell.Invocation{Args: []string{operand, q}, Stdout: &out, Stderr: &stderr, Broker: broker, Budget: c, OperationID: fmt.Sprint(c.generation)})
		if err != nil {
			t.Fatalf("SQL %s on %s: %v stderr=%s", q, operand, err, &stderr)
		}
		all = append(all, fmt.Sprintf("status=%d partial=%t\n%s", res.Status, res.Partial(), &out))
	}
	return all
}
