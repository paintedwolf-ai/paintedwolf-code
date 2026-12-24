package sourceparse

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// SQL has no runtime dependency on declaration-only readers. Running every
// external one first, then a definitions-only SQL read that leaves the
// graph's declaration summaries, must leave each SQL answer, status and parse
// count equal to a cold run. Every rich projection still lowers full syntax:
// a declaration result never stands in for it.
func TestDeclarationReadersDoNotSatisfySQL(t *testing.T) {
	w := workspace{}
	for _, s := range grammar.Samples {
		w[s.Lang+"/"+s.Path] = s.Text
	}
	paths := slices.Sorted(maps.Keys(w))
	type observation struct {
		out            []string
		parses, decls  uint64
		declaredReader int
	}
	observe := func(declarationsFirst bool) observation {
		c := managed(t, w)
		var o observation
		if declarationsFirst {
			for _, path := range paths {
				src := []byte(w[path])
				fileoutline.AnalyzeText(t.Context(), path, src)
				detected := filekind.Detect(t.Context(), filekind.DetectReq{Filename: path, HeadSample: src, Mode: filekind.DepthDeep})
				tags, tree := repomap.TagsFromBytesWithGrammar(t.Context(), path, src, detected.Grammar, repomap.NavigationFacts)
				if tree != nil {
					tree.Release()
				}
				if len(tags.Definitions) > 0 {
					o.declaredReader++
				}
				_, _, _, _ = repomap.DefinitionSpans(t.Context(), "", path, src)
			}
			if c.p.ParseCount() != 0 {
				t.Fatalf("declaration readers used the SQL parser %d times", c.p.ParseCount())
			}
			factQueries(t, c, c.broker, "/db/sample.db", factQueryText[:1])
		}
		statsBefore := c.cache.Stats()
		hits := statsBefore.DeclarationHits + statsBefore.ModuleHits
		firstDef := factQueries(t, c, c.broker, "/db/sample.db", factQueryText[:1])
		statsAfterDef := c.cache.Stats()
		o.decls = (statsAfterDef.DeclarationHits + statsAfterDef.ModuleHits) - hits
		o.out = append(o.out, firstDef...)
		o.out = append(o.out, factQueries(t, c, c.broker, "/db/sample.db", factQueryText[1:])...)
		o.parses = c.p.ParseCount()
		return o
	}
	cold := observe(false)
	first := observe(true)
	// Cold, the definitions query stores summaries without reading them. After
	// the warm-up it reads them, and only it may.
	if cold.parses < uint64(len(paths)) || first.declaredReader == 0 || cold.decls != 0 || first.decls == 0 {
		t.Fatalf("vacuous comparison: %d cold parses for %d files, %d declaration reads, summary hits %d/%d", cold.parses, len(paths), first.declaredReader, cold.decls, first.decls)
	}
	for i := range cold.out {
		if cold.out[i] != first.out[i] {
			t.Fatalf("declarations first changed %s", factQueryText[i])
		}
	}
	if cold.parses != first.parses {
		t.Fatalf("declarations first changed SQL parses %d -> %d", cold.parses, first.parses)
	}
	t.Logf("%d files, %d SQL parses, %d declaration-reader hits, %d summary hits", len(paths), cold.parses, first.declaredReader, first.decls)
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
		res, err := shell.Run(t.Context(), shell.Invocation{Args: []string{operand, q}, Stdout: &out, Stderr: &stderr, Broker: broker, Budget: c, OperationID: fmt.Sprint(c.generation)})
		if err != nil {
			t.Fatalf("SQL %s on %s: %v stderr=%s", q, operand, err, &stderr)
		}
		all = append(all, fmt.Sprintf("status=%d partial=%t\n%s", res.Status, res.Partial(), &out))
	}
	return all
}
