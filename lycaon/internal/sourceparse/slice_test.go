package sourceparse

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

// Both directions traverse the same diamond. An overwritten constant and
// another consumer on the next line must not appear in the slice.
func TestCommandValueDiamond(t *testing.T) {
	w := workspace{"shop.py": `def sink(value): return value
def run():
    total = 90
    total = 5
    left = total + 1
    right = total + 2
    return sink(left + right)
def unused(): return 99
`}
	c := managed(t, w)
	const upstream = `WITH RECURSIVE upstream(id) AS (
  SELECT a.value_id FROM calls c JOIN arguments a USING(site_id)
  WHERE c.callee='shop.sink' AND a.position=0
  UNION
  SELECT d.producer_id FROM dependencies d JOIN upstream u ON d.consumer_id=u.id
  WHERE d.kind IN ('value','argument','result'))
 SELECT n.line,n.col FROM upstream u JOIN nodes n ON n.id=u.id WHERE n.kind='integer' ORDER BY n.line,n.col;`
	const downstream = `WITH RECURSIVE downstream(id) AS (
  SELECT id FROM nodes WHERE kind='integer' AND line=4
  UNION
  SELECT d.consumer_id FROM dependencies d JOIN downstream x ON d.producer_id=x.id)
 SELECT n.line,n.col FROM downstream x JOIN nodes n ON n.id=x.id WHERE n.kind='binary_operator' ORDER BY n.line,n.col;`
	for range 2 {
		if got := c.query(t, upstream, 3); got != "4|13\n5|20\n6|21\n" {
			t.Fatalf("wrong upstream literals: %q", got)
		}
		if got := c.query(t, downstream, 3); got != "5|12\n6|13\n7|17\n" {
			t.Fatalf("wrong downstream consumers: %q", got)
		}
		if c.p.ParseCount() != 1 {
			t.Fatalf("traversals parsed %d times", c.p.ParseCount())
		}
	}
}

func TestWideResultDependenciesExposeABoundedCut(t *testing.T) {
	w := workspace{"many.py": "def choose(x):\n" + strings.Repeat("    if x: return 1\n", 80) + "    return 2\n" + strings.Repeat("choose(0)\n", 80)}
	r := w.inspect(t, graph.NewCacheWithBudget(nil), New())
	count := 0
	for _, row := range r.Tables["edges"] {
		if row[2] == "result" {
			count++
		}
	}
	if count == 0 || count > len(r.Tables["nodes"]) {
		t.Fatalf("unbounded result links: %d", count)
	}
	for _, row := range r.Tables["diagnostics"] {
		if row[0] == "dependency_limit" && row[2] == "edges" && row[7] != nil {
			return
		}
	}
	t.Fatalf("no witnessed traversal cut for %d links", count)
}

func TestCommandStorageVersionsAndEffects(t *testing.T) {
	w := workspace{"logic.py": `def choose(flag):
    cost = 1
    if flag:
        cost = 2
        cost = 3
    else:
        cost = cost + 4
    return cost

def capture():
    price = 50
    def read():
        return price
    price = 60
    return read()
`}
	c := managed(t, w)
	const writes = `SELECT w.line,r.line,d.certainty FROM dependencies d
JOIN nodes w ON w.id=d.producer_id JOIN nodes r ON r.id=d.consumer_id
WHERE d.kind='value' AND w.name=r.name AND w.name IN ('price','cost')
ORDER BY w.line,r.line;`
	const branches = `SELECT c.line,w.line FROM dependencies d JOIN nodes c ON c.id=d.producer_id
JOIN nodes w ON w.id=d.consumer_id WHERE d.kind='control' AND w.name='cost' ORDER BY w.line;`
	for range 2 {
		if got := c.query(t, writes, 3); got != "2|7|proven\n5|8|possible\n7|8|possible\n11|13|possible\n14|13|possible\n" {
			t.Fatalf("wrong reaching storage versions: %q", got)
		}
		if got := c.query(t, branches, 3); got != "3|4\n3|5\n3|7\n" {
			t.Fatalf("wrong conditional writes: %q", got)
		}
	}
	c = managed(t, workspace{"cleanup.go": "package p\nfunc cleanup(){}\nfunc run(){\n defer cleanup()\n cleanup()\n}\n"})
	const effects = `SELECT p.line,c.line,d.certainty FROM dependencies d JOIN nodes p ON p.id=d.producer_id
JOIN nodes c ON c.id=d.consumer_id WHERE d.kind='effect' AND p.kind='call_expression';`
	if got := c.query(t, effects, 3); got != "4|3|possible\n" {
		t.Fatalf("wrong deferred effects: %q", got)
	}
}

func TestControlTransferDoesNotClaimDominance(t *testing.T) {
	for _, tc := range []struct{ reason, body string }{
		{"nested_branch", "if flag:\n        if more:\n            total=1"},
		{"control_transfer", "if flag:\n        total=1\n        return 2"},
		{"control_transfer", "if flag:\n        total=1\n        raise ValueError"},
		{"control_transfer", "for x in data:\n        if flag: continue\n        total=x"},
		{"comprehension_scope", "items=[total for total in data]"},
		{"unknown_writer", "total+=1"},
	} {
		w := workspace{"flow.py": "def run(flag,more,data):\n    total=0\n    " + tc.body + "\n    return total\n"}
		c := managed(t, w)
		const proven = `SELECT count(*) FROM dependencies d JOIN nodes w ON w.id=d.producer_id JOIN nodes r ON r.id=d.consumer_id WHERE w.name='total' AND r.name='total' AND d.kind='value' AND d.certainty='proven';`
		if got := c.query(t, proven, 3); got != "0\n" {
			t.Errorf("false dominance in %q: %q", tc.body, got)
		}
		if got := c.query(t, "SELECT count(*) FROM diagnostics WHERE reason='"+tc.reason+"' AND relation='edges';", 0); got == "0\n" || got == "" {
			t.Errorf("missing %s for %q: %q", tc.reason, tc.body, got)
		}
	}
	c := managed(t, workspace{"flow.py": "def run(flag):\n    if flag: total=1\n    return total\n"})
	if got := c.query(t, "SELECT line FROM diagnostics WHERE reason='uninitialized_local' AND relation='edges';", 0); got != "3\n" {
		t.Fatalf("missing conditional initialization gap %q", got)
	}
}

// The recursive argument reads its own parameter. UNION on node identity
// must converge without erasing the distinct outer argument and alias.
func TestRecursiveArgumentsAndUncertainWriters(t *testing.T) {
	w := workspace{"cycle.py": `def cycle(value):
    return cycle(value)
def run():
    seed=11
    alias=seed
    return cycle(alias)
def unknown(box,opaque):
    box.value=opaque()
    return cycle(box.value)
`}
	c := managed(t, w)
	const forward = `WITH RECURSIVE seen(id) AS (
 SELECT id FROM nodes WHERE kind='integer' AND line=4
 UNION
 SELECT d.consumer_id FROM dependencies d JOIN seen s ON s.id=d.producer_id
 WHERE d.kind IN ('argument','value','result'))
 SELECT n.line,n.col FROM seen JOIN nodes n USING(id) ORDER BY n.line,n.col;`
	const reverse = `WITH RECURSIVE seen(id) AS (
 SELECT a.value_id FROM calls c JOIN arguments a USING(site_id)
 WHERE c.line=2 AND a.position=0
 UNION
 SELECT d.producer_id FROM dependencies d JOIN seen s ON s.id=d.consumer_id
 WHERE d.kind IN ('argument','value','result'))
 SELECT n.line,n.col FROM seen JOIN nodes n USING(id) ORDER BY n.line,n.col;`
	const direct = "1|11\n2|18\n4|5\n4|10\n5|5\n5|11\n6|18\n"
	for range 2 {
		if got := c.query(t, forward, 3); got != direct {
			t.Fatalf("downstream cycle: %q", got)
		}
		if got := c.query(t, reverse, 3); got != direct+"9|18\n" {
			t.Fatalf("upstream cycle: %q", got)
		}
		if got := c.query(t, "SELECT reason,line FROM diagnostics WHERE relation='edges' AND reason='unknown_writer';", 0); got != "unknown_writer|8\n" {
			t.Fatalf("missing uncertain alias: %q", got)
		}
		if got := c.query(t, "SELECT n.line,n.col FROM dependencies d JOIN nodes n ON n.id=d.evidence_id WHERE d.kind='effect' AND d.certainty='possible';", 3); got != "8|5\n" {
			t.Fatalf("missing effect witness: %q", got)
		}
	}
}
