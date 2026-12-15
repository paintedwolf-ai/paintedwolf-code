package vocabsets

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

func sortedVocabKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func vocabNames(vs []*invariants.Vocabulary) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.Name)
	}
	return out
}

func TestStrictSupersetBoundaries(t *testing.T) {
	corpus, err := invariants.Shared()
	if err != nil {
		t.Fatalf("invariants.Shared: %v", err)
	}
	vocabs := corpus.Vocabularies()

	taskScope, ok := vocabs.ByName("TaskScopeMode")
	if !ok || len(taskScope.Values) != 2 {
		t.Fatalf("expected 2-member TaskScopeMode vocabulary, got ok=%v len=%d", ok, len(taskScope.Values))
	}
	changeOrigin, ok := vocabs.ByName("SourceChangeOrigin")
	if !ok || len(changeOrigin.Values) < 3 {
		t.Fatalf("expected >=3-member SourceChangeOrigin vocabulary, got ok=%v len=%d", ok, len(changeOrigin.Values))
	}
	progressState, ok := vocabs.ByName("ProgressState")
	if !ok || len(progressState.Values) != 3 {
		t.Fatalf("expected 3-member ProgressState vocabulary, got ok=%v", ok)
	}
	if _, ok := vocabs.ByName("ProgressItemState"); !ok {
		t.Fatal("missing ProgressItemState vocabulary")
	}

	paddedTaskScope := append(sortedVocabKeys(taskScope.Values), "admin")
	sort.Strings(paddedTaskScope)
	paddedOrigin := append(sortedVocabKeys(changeOrigin.Values), "custom")
	sort.Strings(paddedOrigin)
	paddedProgress := append(sortedVocabKeys(progressState.Values), "optional")
	sort.Strings(paddedProgress)

	// 1. same_domain catches padded copies at ANY size, including |V|=2.
	for _, tc := range []struct {
		name string
		set  LiteralSet
		want []string
	}{
		{
			name: "go-same-domain-size-2",
			set:  LiteralSet{Lang: "go", File: "lycaon/internal/foo/bar.go", Shape: "map", Domain: "TaskScopeMode", Members: paddedTaskScope},
			want: []string{"TaskScopeMode"},
		},
		{
			name: "ts-same-domain-size-2",
			set:  LiteralSet{Lang: "ts", File: "lycaon-den/src/foo/bar.ts", Shape: "record", Domain: "TaskScopeMode", Members: paddedTaskScope},
			want: []string{"TaskScopeMode"},
		},
		{
			name: "go-same-domain-size-3plus",
			set:  LiteralSet{Lang: "go", File: "lycaon/internal/foo/bar.go", Shape: "map", Domain: "SourceChangeOrigin", Members: paddedOrigin},
			want: []string{"SourceChangeOrigin"},
		},
	} {
		if got := vocabNames(strictSupersetDomains(vocabs, tc.set)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: strictSupersetDomains = %v, want %v", tc.name, got, tc.want)
		}
	}

	// 2. Untyped sets: |V|=2 unrelated overlap is not flagged; |V|>=3 padded copies ARE caught across all 4 languages.
	untypedSize2 := LiteralSet{Lang: "py", File: "scripts/foo/ops.py", Shape: "set", Members: []string{"create", "delete", "read", "write"}}
	if got := vocabNames(strictSupersetDomains(vocabs, untypedSize2)); len(got) != 0 {
		t.Errorf("untyped |V|=2 overlap unexpectedly flagged: %v", got)
	}
	for _, tc := range []struct {
		name string
		set  LiteralSet
	}{
		{"go-untyped-padded", LiteralSet{Lang: "go", File: "lycaon/internal/foo/p.go", Shape: "map", Members: paddedOrigin}},
		{"ts-untyped-padded", LiteralSet{Lang: "ts", File: "lycaon-den/src/foo/p.ts", Shape: "array", Members: paddedOrigin}},
		{"py-untyped-padded", LiteralSet{Lang: "py", File: "scripts/foo/p.py", Shape: "set", Members: paddedOrigin}},
		{"yaml-untyped-padded", LiteralSet{Lang: "yaml", File: "lycaon/config/p.yaml", Shape: "sequence", Members: paddedOrigin}},
	} {
		got := vocabNames(strictSupersetDomains(vocabs, tc.set))
		if !slices.Contains(got, "SourceChangeOrigin") {
			t.Errorf("%s: expected SourceChangeOrigin in strictSupersetDomains, got %v", tc.name, got)
		}
		if changeOrigin.ContainsAll(tc.set.Members) {
			t.Errorf("%s: padded copy unexpectedly matched exact ContainsAll", tc.name)
		}
	}

	// 3. Genuinely resolved different declared domain (other_domain) is excluded.
	otherDomainSet := LiteralSet{
		Lang:    "yaml",
		File:    "lycaon/config/packs/painted-wolf/platform/tools/schemas/command.yaml",
		Shape:   "sequence",
		Domain:  "ProgressItemState",
		Members: paddedProgress,
	}
	if got := vocabNames(strictSupersetDomains(vocabs, otherDomainSet)); len(got) != 0 {
		t.Errorf("resolved other_domain(ProgressItemState) unexpectedly flagged: %v", got)
	}

	// 4. Unresolved or bogus Domain markers AND unrecognized group suffixes on real vocab names MUST NOT evade checks.
	for _, bogus := range []string{
		"BogusDomain",
		"UnresolvedLocalType",
		"PlacementSide",
		"ProgressState.nonexistent_group",
		"SourceChangeOrigin.bogus_group",
		"ProgressItemState.unknown_group",
	} {
		evadeAttempt := LiteralSet{
			Lang:    "ts",
			File:    "lycaon-den/src/foo/evade.ts",
			Shape:   "array",
			Domain:  bogus,
			Members: paddedOrigin,
		}
		got := vocabNames(strictSupersetDomains(vocabs, evadeAttempt))
		if !slices.Contains(got, "SourceChangeOrigin") {
			t.Errorf("bogus/unrecognized domain %q evaded strictSupersetDomains (got %v, want SourceChangeOrigin)", bogus, got)
		}
	}

	// 5. Exact and strict-subset sets are handled by existing ContainsAll, not strictSupersetDomains.
	exactOrigin := LiteralSet{Lang: "go", File: "lycaon/internal/foo/exact.go", Shape: "slice", Members: sortedVocabKeys(changeOrigin.Values)}
	if got := vocabNames(strictSupersetDomains(vocabs, exactOrigin)); len(got) != 0 {
		t.Errorf("exact match unexpectedly flagged as strict superset: %v", got)
	}
	if !slices.Contains(vocabNames(collectionDomains(vocabs, exactOrigin)), "SourceChangeOrigin") {
		t.Errorf("existing collectionDomains failed to catch exact match")
	}
}

// TestStrictSupersetLanguageExtractors exercises the actual Go, TypeScript,
// Python, and YAML extractors using small controlled fixtures and mutation
// controls (exact vs padded) without freezing current production violations.
func TestStrictSupersetLanguageExtractors(t *testing.T) {
	corpus, err := invariants.Shared()
	if err != nil {
		t.Fatalf("invariants.Shared: %v", err)
	}
	vocabs := corpus.Vocabularies()
	changeOrigin, ok := vocabs.ByName("SourceChangeOrigin")
	if !ok {
		t.Fatal("missing SourceChangeOrigin vocabulary")
	}
	baseVals := sortedVocabKeys(changeOrigin.Values)
	paddedVals := append(slices.Clone(baseVals), "custom")
	sort.Strings(paddedVals)

	quoteList := func(xs []string) string {
		q := make([]string, len(xs))
		for i, x := range xs {
			q[i] = `"` + x + `"`
		}
		return strings.Join(q, ", ")
	}

	// 1. Go extractor fixture + mutation control
	extractGoFixture := func(vals []string) []LiteralSet {
		src := "package fixture\nvar modes = []string{" + quoteList(vals) + "}\n"
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "fixture.go", src, 0)
		if err != nil {
			t.Fatalf("parse Go fixture: %v", err)
		}
		var out []LiteralSet
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if shape, members, ok := goCompositeStringMembers(lit, nil); ok {
				out = append(out, LiteralSet{
					File:    "lycaon/internal/fixture/modes.go",
					Line:    fset.Position(lit.Pos()).Line,
					Lang:    "go",
					Shape:   shape,
					Members: members,
				})
			}
			return true
		})
		return out
	}
	if got := extractGoFixture(baseVals); len(got) != 1 || len(strictSupersetDomains(vocabs, got[0])) != 0 {
		t.Errorf("Go exact fixture: sets=%d, unexpected superset", len(got))
	}
	if got := extractGoFixture(paddedVals); len(got) != 1 || !slices.Contains(vocabNames(strictSupersetDomains(vocabs, got[0])), "SourceChangeOrigin") {
		t.Errorf("Go padded mutation: expected SourceChangeOrigin strict superset, got %+v", got)
	}

	// 2. TypeScript extractor fixture + mutation control
	extractTSFixture := func(vals []string) []LiteralSet {
		src := []byte("export const MODES = [" + quoteList(vals) + "] as const;\n")
		tree, lang, err := invariants.ParseTreeSitter("typescript", src)
		if err != nil {
			t.Fatalf("parse TS fixture: %v", err)
		}
		defer tree.Release()
		var out []LiteralSet
		walkTSNode(tree.RootNode(), lang, src, "lycaon-den/src/fixture/modes.ts", tsImports{}, &out)
		return out
	}
	if got := extractTSFixture(baseVals); len(got) != 1 || len(strictSupersetDomains(vocabs, got[0])) != 0 {
		t.Errorf("TS exact fixture: sets=%d, unexpected superset", len(got))
	}
	if got := extractTSFixture(paddedVals); len(got) != 1 || !slices.Contains(vocabNames(strictSupersetDomains(vocabs, got[0])), "SourceChangeOrigin") {
		t.Errorf("TS padded mutation: expected SourceChangeOrigin strict superset, got %+v", got)
	}

	// 3. Python extractor fixture + mutation control
	extractPyFixture := func(vals []string) []LiteralSet {
		src := []byte("MODES = {" + quoteList(vals) + "}\n")
		tree, lang, err := invariants.ParseTreeSitter("python", src)
		if err != nil {
			t.Fatalf("parse Python fixture: %v", err)
		}
		defer tree.Release()
		var out []LiteralSet
		walkPyNode(tree.RootNode(), lang, src, "scripts/fixture/modes.py", &out)
		return out
	}
	if got := extractPyFixture(baseVals); len(got) != 1 || len(strictSupersetDomains(vocabs, got[0])) != 0 {
		t.Errorf("Python exact fixture: sets=%d, unexpected superset", len(got))
	}
	if got := extractPyFixture(paddedVals); len(got) != 1 || !slices.Contains(vocabNames(strictSupersetDomains(vocabs, got[0])), "SourceChangeOrigin") {
		t.Errorf("Python padded mutation: expected SourceChangeOrigin strict superset, got %+v", got)
	}

	// 4. YAML extractor fixture + mutation control
	extractYAMLFixture := func(vals []string) []LiteralSet {
		src := []byte("modes: [" + strings.Join(vals, ", ") + "]\n")
		var doc yaml.Node
		if err := yaml.Unmarshal(src, &doc); err != nil {
			t.Fatalf("parse YAML fixture: %v", err)
		}
		var out []LiteralSet
		walkYAMLNode(&doc, "lycaon/config/fixture/modes.yaml", "", "", &out)
		return out
	}
	if got := extractYAMLFixture(baseVals); len(got) != 1 || len(strictSupersetDomains(vocabs, got[0])) != 0 {
		t.Errorf("YAML exact fixture: sets=%d, unexpected superset", len(got))
	}
	if got := extractYAMLFixture(paddedVals); len(got) != 1 || !slices.Contains(vocabNames(strictSupersetDomains(vocabs, got[0])), "SourceChangeOrigin") {
		t.Errorf("YAML padded mutation: expected SourceChangeOrigin strict superset, got %+v", got)
	}
}
