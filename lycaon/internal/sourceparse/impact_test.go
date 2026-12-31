package sourceparse

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/filekind"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

type historyFixture struct {
	leased
	command *command
}
type comparisonFixture struct {
	leased
	incomplete bool
}

func (c comparisonFixture) Files(ctx context.Context, reads graph.Reads) ([]graph.File, error) {
	files, err := c.leased.Files(ctx, reads)
	if c.incomplete {
		return files, graph.ErrInventoryPartial
	}
	return files, err
}
func (h historyFixture) Base(_ context.Context, _ graph.Reads) (graph.View, error) {
	h.command.baseReads++
	if h.command.base == nil {
		return nil, errors.New("no authorized comparison")
	}
	return comparisonFixture{leased{h.command.base, h.key, -1}, h.command.incomplete}, nil
}

func TestRevisionEvidenceThroughCommand(t *testing.T) {
	w := workspace{"shop.py": "def helper(): return 7\ndef run(): return helper() + helper()\n"}
	c := managed(t, w)
	if got := c.query(t, "SELECT count(*) FROM calls;", 0); got != "2\n" || c.baseReads != 0 {
		t.Fatalf("unexpected historical work: %q %d", got, c.baseReads)
	}
	const delta = "SELECT kind,name FROM changes ORDER BY name;"
	if got := c.query(t, delta, 3); got != "" {
		t.Fatalf("invented history: %q", got)
	}
	c.base = workspace{"shop.py": w["shop.py"]}
	if got := c.query(t, delta, 0); got != "" || c.parses.Load() != 1 {
		t.Fatalf("identity: %q, parses %d", got, c.parses.Load())
	}
	if got := c.query(t, "SELECT count(*),sum(before_id=after_id) FROM definition_pairs;", 0); got != "2|2\n" {
		t.Fatalf("unchanged file lost identity: %q", got)
	}
	w["shop.py"] = "def helper(): return 8\ndef run(): return helper() + helper()\n"
	const affected = "SELECT x.name,n.kind,n.line,n.col,v.role FROM changes x JOIN changed_values v USING(change_id) JOIN nodes n ON n.id=v.value_id;"
	if got := c.query(t, affected, 0); got != "shop.helper|integer|1|22|return\n" {
		t.Fatalf("unexpected seeds: %q", got)
	}
	if got := c.query(t, "SELECT x.name,c.caller,count(DISTINCT c.site_id) FROM changes x JOIN calls c ON c.callee_id=x.after_id GROUP BY x.name,c.caller;", 0); got != "shop.helper|shop.run|2\n" {
		t.Fatalf("lost same-line calls %q", got)
	}
	w["shop.py"] = "def run(): return 0\n"
	const removed = "SELECT x.old_name,d.qualified_name,count(*) FROM changes x JOIN base_calls b ON b.callee_id=x.before_id JOIN definition_pairs p ON p.before_id=b.caller_id JOIN definitions d ON d.id=p.after_id WHERE x.kind='removed' GROUP BY x.old_name,d.qualified_name;"
	if got := c.query(t, removed, 0); got != "shop.helper|shop.run|2\n" {
		t.Fatalf("lost former callers %q", got)
	}
	c.incomplete = true
	if got := c.query(t, removed, 3); got != "" {
		t.Fatalf("partial inventory inferred removal %q", got)
	}
	c.base = workspace{}
	if got := c.query(t, delta, 3); got != "uncertain|shop.run\n" {
		t.Fatalf("partial inventory inferred addition %q", got)
	}
}

func TestMovedRenamedAndAmbiguousDeclarations(t *testing.T) {
	w := workspace{"shop.py": "def fresh(): return 11\n", "new.py": "def moved(): return 22\n"}
	c := managed(t, w)
	c.base = workspace{"shop.py": "def old(): return 11\n", "old.py": w["new.py"]}
	const query = "SELECT kind,old_name,name FROM changes ORDER BY kind;"
	if got := c.query(t, query, 0); got != "moved|old.moved|new.moved\nrenamed|shop.old|shop.fresh\n" {
		t.Fatalf("correspondence %q", got)
	}
	w["shop.py"] += "def duplicate(): return 11\n"
	if got := c.query(t, "SELECT count(*),sum(before_id IS NULL),sum(after_id IS NULL),sum(match_state='ambiguous') FROM changes WHERE kind='uncertain';", 3); got != "3|2|1|3\n" {
		t.Fatalf("ambiguous match: %q", got)
	}
}

func TestChangedValuesDoNotShiftAcrossEdits(t *testing.T) {
	const query = `SELECT n.line,n.col,v.role FROM changed_values v JOIN nodes n ON n.id=v.value_id ORDER BY 1,2,3;`
	for _, tc := range []struct {
		name, old, next, expected string
		status                    int
	}{
		{"insert before old input", "    pay(1)\n    pay(2)", "    pay(3)\n    pay(1)\n    pay(2)", "2|9|input\n", 3},
		{"insert before old branch", "    if ready: pass", "    if extra: pass\n    if ready: pass", "2|8|condition\n", 3},
		{"duplicate inserted", "    pay(1)", "    pay(1)\n    pay(1)", "", 3},
		{"duplicate removed", "    pay(1)\n    pay(1)", "    pay(1)", "", 3},
		{"offsetting effects", "    pay(1)\n    log(2)", "    log(2)\n    audit(3)", "3|11|input\n", 3},
		{"effect only", "    pay(1)", "    audit(1)", "", 3},
		{"body only", "    pass", "    raise Error", "", 3},
		{"write destination", "    x=3", "    y=3", "", 3},
		{"write value", "    x=3", "    x=4", "2|7|write\n", 0},
		{"branch condition", "    if ready: pass", "    if other: pass", "2|8|condition\n", 0},
		{"argument", "    pay(1)", "    pay(2)", "2|9|input\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const header = "def run():\n"
			c := managed(t, workspace{"logic.py": header + tc.next + "\n"})
			c.base = workspace{"logic.py": header + tc.old + "\n"}
			for range 2 {
				if got := c.query(t, query, tc.status); got != tc.expected {
					t.Fatalf("misattributed value: %q expected %q", got, tc.expected)
				}
			}
			if c.parses.Load() != 2 {
				t.Fatalf("warm comparison parsed %d trees", c.parses.Load())
			}
		})
	}
}

func TestChangeIdentityAcrossGrammars(t *testing.T) {
	for _, lang := range filekind.SupportedLanguages() {
		t.Run(lang, func(t *testing.T) {
			if lang == "promql" {
				c := managed(t, workspace{"load.promql": "rate(metric[10m])"})
				c.base = workspace{"load.promql": "rate(metric[5m])"}
				const query = "SELECT DISTINCT x.kind,n.path FROM changes x JOIN definitions n ON n.id=x.after_id WHERE n.kind='module';"
				if got := c.query(t, query, 3); got != "modified|load.promql\n" {
					t.Fatalf("selector edit was lost: %q", got)
				}
				return
			}
			tc, ok := editable[lang]
			if !ok || !strings.Contains(tc.source, "old") {
				t.Fatalf("missing independent change fixture for %s", lang)
			}
			live := strings.ReplaceAll(tc.source, "old", "fresh")
			c := managed(t, workspace{tc.path: live})
			c.base = workspace{tc.path: tc.source}
			const query = `SELECT x.kind,x.match_state,x.before_id IS NOT NULL,x.after_id IS NOT NULL,
coalesce(p.match_state,''),x.before_id IS x.after_id,coalesce(d.name,'')
FROM changes x LEFT JOIN definitions d ON d.id=x.after_id
LEFT JOIN definition_pairs p ON p.before_id=x.before_id AND p.after_id=x.after_id
WHERE d.name IN ('old','fresh','other') OR x.old_name LIKE '%.old' OR x.old_name LIKE '%.other'
ORDER BY x.kind;`
			expectedRows := "renamed|matched|1|1|renamed|0|fresh\n"
			status := 0
			switch lang {
			case "dockerfile":
				// Both stages inherit the same upstream image. Image tags
				// alone cannot establish a unique image correspondence.
				status = 3
				fallthrough
			case "xml", "yaml", "html", "hcl", "json", "proto":
				expectedRows = "added|unmatched|0|1||0|fresh\nremoved|unmatched|1|0||0|\n"
			}
			for range 2 {
				if got := c.query(t, query, status); got != expectedRows {
					t.Fatalf("wrong before/live identity %q, want %q", got, expectedRows)
				}
			}
			expected := uint64(2)
			if lang == "vue" {
				expected = 4
			}
			if c.parses.Load() != expected {
				t.Fatalf("warm comparison parsed %d trees, expected %d", c.parses.Load(), expected)
			}
		})
	}
}

func TestChangedMappingConsumerEvidence(t *testing.T) {
	const src = `def adapt(payload):
    match payload:
        case {"value": item}:
            return 42
    return 0
def direct(): return adapt({"value": 1})
def tuple_only(): return adapt((1,))
def opaque(callback): return adapt(callback())
def discard(): adapt({"value": 2})
def alias(payload):
    other=payload
    return adapt(other)
`
	w := workspace{"shape.py": src}
	c := managed(t, w)
	c.base = workspace{"shape.py": strings.Replace(src, "42", "41", 1)}
	const query = `SELECT c.line,c.returned,d.certainty,n.line
 FROM changed_values x
 JOIN dependencies d ON d.producer_id=x.value_id AND d.kind='result'
 JOIN calls c ON c.site_id=d.consumer_id
 JOIN nodes n ON n.id=d.evidence_id
 WHERE x.role='return' ORDER BY c.line;`
	for range 2 {
		if got := c.query(t, query, 3); got != "6|1|possible|6\n8|1|possible|8\n9|0|possible|9\n12|1|possible|12\n" {
			t.Fatalf("incompatible return or lost uncertain consumer %q", got)
		}
		if got := c.query(t, "SELECT line FROM calls WHERE callee='shape.adapt' ORDER BY line;", 3); got != "6\n7\n8\n9\n12\n" {
			t.Fatalf("call reachability was filtered by result dependence: %q", got)
		}
		if got := c.query(t, "SELECT line FROM unresolved_calls WHERE spelling='callback';", 0); got != "8\n" {
			t.Fatalf("lost callback gap: %q", got)
		}
	}
}

func TestRepeatedNamesNeedExactUnchangedInput(t *testing.T) {
	const source = "def handle(): return 1\ndef handle(): return 2\n"
	w := workspace{"versions.py": source, "other.py": "def helper(): return 4\n"}
	c := managed(t, w)
	c.base = workspace{"versions.py": source, "other.py": "def helper(): return 3\n"}
	const delta = "SELECT kind,name FROM changes ORDER BY kind,name;"
	if got := c.query(t, delta, 0); got != "modified|other.helper\n" {
		t.Fatalf("identical overloads became changes: %q", got)
	}
	const identities = `SELECT d.path,count(DISTINCT p.before_id),count(DISTINCT p.after_id),sum(p.before_id=p.after_id)
FROM definition_pairs p JOIN definitions d ON d.id=p.after_id GROUP BY d.path ORDER BY d.path;`
	if got := c.query(t, identities, 0); got != "other.py|1|1|0\nversions.py|2|2|2\n" {
		t.Fatalf("only the unchanged overloads should keep their identity: %q", got)
	}
	w["other.py"] = c.base["other.py"]
	if got := c.query(t, delta, 0); got != "" {
		t.Fatalf("identical files disagree: %q", got)
	}
	w["versions.py"] = "def handle(): return 2\ndef handle(): return 1\n"
	if got := c.query(t, "SELECT count(*),sum(before_id IS NULL),sum(after_id IS NULL) FROM changes WHERE kind='uncertain';", 3); got != "4|2|2\n" {
		t.Fatalf("guessed overload mapping: %q", got)
	}
}

// Callers of callers are reached through the live calls, and through the
// calls of the compared version when the changed function is gone.
func TestIndirectCallersOfAChangedFunction(t *testing.T) {
	t.Parallel()
	const src = `def helper(): return 7
def middle(n): return helper() + (top(n - 1) if n else 0)
def top(n): return middle(n)
def aside(): return 1
`
	w := workspace{"shop.py": strings.Replace(src, "7", "8", 1)}
	c := managed(t, w)
	c.base = workspace{"shop.py": src}
	const live = `WITH RECURSIVE reach(id) AS (
  SELECT after_id FROM changes WHERE kind='modified'
  UNION
  SELECT c.caller_id FROM calls c JOIN reach r ON c.callee_id=r.id)
 SELECT d.qualified_name FROM reach r JOIN definitions d USING(id) ORDER BY 1;`
	if got := c.query(t, live, 0); got != "shop.helper\nshop.middle\nshop.top\n" {
		t.Errorf("live callers %q", got)
	}
	w["shop.py"] = strings.Replace(src, "def helper(): return 7\n", "", 1)
	const former = `WITH RECURSIVE reach(id) AS (
  SELECT before_id FROM changes WHERE kind='removed'
  UNION
  SELECT c.caller_id FROM base_calls c JOIN reach r ON c.callee_id=r.id)
 SELECT d.qualified_name FROM reach r JOIN definition_pairs p ON p.before_id=r.id JOIN definitions d ON d.id=p.after_id ORDER BY 1;`
	if got := c.query(t, former, 0); got != "shop.middle\nshop.top\n" {
		t.Errorf("callers of the removed function %q", got)
	}
}

func TestChangedValueReachesWhatItsWriteAffects(t *testing.T) {
	t.Parallel()
	const src = "def save(box):\n    box.total = 1\n    count = 5\n"
	c := managed(t, workspace{"shop.py": strings.Replace(src, "1", "2", 1)})
	c.base = workspace{"shop.py": src}
	const observed = `SELECT x.role,n.line,n.col,d.certainty FROM changed_values x
 JOIN dependencies d ON d.producer_id=x.value_id AND d.kind='effect'
 JOIN nodes n ON n.id=d.consumer_id;`
	if got := c.query(t, observed, 3); got != "write|2|5|possible\n" {
		t.Errorf("the changed write affects %q", got)
	}
}
