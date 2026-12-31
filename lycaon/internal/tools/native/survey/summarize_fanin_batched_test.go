package survey

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testutil"
)

func fanInTieFixture(t *testing.T, dir string) {
	t.Helper()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.22\n")
	writeFile(t, dir, "alpha/a.go", "package alpha\nfunc A() {}\n")
	writeFile(t, dir, "beta/b.go", "package beta\nfunc B() {}\n")
	writeFile(t, dir, "use/u1.go", "package use\n\nimport \"example.com/app/beta\"\n\nfunc U1() { _ = beta.B }\n")
	writeFile(t, dir, "use/u2.go", "package use\n\nimport \"example.com/app/beta\"\n\nfunc U2() { _ = beta.B }\n")
	writeFile(t, dir, "use/u3.go", "package use\n\nimport \"example.com/app/beta\"\n\nfunc U3() { _ = beta.B }\n")
	writeFile(t, dir, "other/o.go", "package other\n\nimport \"example.com/app/alpha\"\n\nfunc O() { _ = alpha.A }\n")
}

func fanInImportanceScore(imp summarize.SubtreeImportance, prefix string) int {
	if imp == nil {
		return 0
	}
	for path, c := range imp {
		if path == prefix || path == prefix+"/b.go" || path == prefix+"/a.go" {
			return c.DocLinks + c.FanIn
		}
	}
	return 0
}

func TestFanInSingleBatchedPass(t *testing.T) {
	dir := t.TempDir()
	fanInTieFixture(t, dir)

	caps := summarize.DefaultCaps()
	caps.Pack.SubtreeDoclinkMax = 0
	caps.Pack.SubtreeFaninMax = 64
	caps.Pack.SubtreeFaninGrepMax = 1
	g := testSummarizeGatherer(t, dir, caps)
	res, err := g.Gather(context.Background(), summarize.Request{Path: ".", Task: "explain"})
	testutil.FailErr(t, "gather", err)

	if res.Stats.FaninGrepPasses > 1 {
		t.Fatalf("fanin_grep_passes = %d, want ≤ 1", res.Stats.FaninGrepPasses)
	}
	if res.Stats.FaninGrepPasses == 0 {
		t.Fatal("expected one batched fan-in grep pass")
	}
	if res.Importance == nil {
		t.Fatal("expected fan-in importance")
	}
	beta := fanInImportanceScore(res.Importance, "beta")
	alpha := fanInImportanceScore(res.Importance, "alpha")
	if beta <= alpha {
		t.Fatalf("beta fan-in = %d should beat alpha %d; imp=%+v", beta, alpha, res.Importance)
	}
}

func TestFanInGrepCapDisables(t *testing.T) {
	dir := t.TempDir()
	fanInTieFixture(t, dir)

	caps := summarize.DefaultCaps()
	caps.Pack.SubtreeFaninMax = 64
	caps.Pack.SubtreeFaninGrepMax = 0
	g := testSummarizeGatherer(t, dir, caps)
	res, err := g.Gather(context.Background(), summarize.Request{Path: ".", Task: "explain"})
	testutil.FailErr(t, "gather", err)

	if res.Stats.FaninGrepPasses != 0 {
		t.Fatalf("fanin_grep_passes = %d, want 0 when cap disabled", res.Stats.FaninGrepPasses)
	}
	for _, c := range res.Importance {
		if c.FanIn > 0 {
			t.Fatalf("grep cap=0 must not accrue fan-in; got %+v", res.Importance)
		}
	}
}

func TestFanInContentionBandOnly(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.22\n")
	// Unequal immediate denseness (shallow Files counts) — not deep def counts.
	for i := 0; i < 5; i++ {
		writeFile(t, dir, fmt.Sprintf("parent/big/b%d.go", i), "package big\nfunc B() {}\n")
	}
	writeFile(t, dir, "parent/small/s.go", "package small\nfunc S() {}\n")
	for i := 0; i < 5; i++ {
		writeFile(t, dir, fmt.Sprintf("importers/i%d.go", i), "package imp\n\nimport \"example.com/app/parent/big\"\n\nfunc F() { _ = big.B }\n")
	}

	caps := summarize.DefaultCaps()
	caps.Pack.SubtreeFaninMax = 64
	caps.Pack.SubtreeFaninGrepMax = 1
	g := testSummarizeGatherer(t, dir, caps)
	res, err := g.Gather(context.Background(), summarize.Request{Path: "parent", Task: "explain"})
	testutil.FailErr(t, "gather", err)

	if res.Stats.FaninGrepPasses != 0 {
		t.Fatalf("unequal-material siblings should skip fan-in grep; passes=%d imp=%+v", res.Stats.FaninGrepPasses, res.Importance)
	}
}

func TestFanInNoPileExpansion(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.22\n")
	writeFile(t, dir, "parent/alpha/a.go", "package alpha\nfunc A() {}\n")
	writeFile(t, dir, "parent/beta/b.go", "package beta\nfunc B() {}\n")
	// Importers live outside target "parent" so they are absent from the baseline structure pile.
	writeFile(t, dir, "use/u1.go", "package use\n\nimport \"example.com/app/parent/beta\"\n\nfunc U1() { _ = beta.B }\n")
	writeFile(t, dir, "use/u2.go", "package use\n\nimport \"example.com/app/parent/beta\"\n\nfunc U2() { _ = beta.B }\n")
	writeFile(t, dir, "use/u3.go", "package use\n\nimport \"example.com/app/parent/beta\"\n\nfunc U3() { _ = beta.B }\n")
	writeFile(t, dir, "other/o.go", "package other\n\nimport \"example.com/app/parent/alpha\"\n\nfunc O() { _ = alpha.A }\n")

	type candKey struct {
		path string
		kind string
	}
	multiplicities := func(cands []summarize.StructureCandidate) map[candKey]int {
		counts := make(map[candKey]int, len(cands))
		for _, c := range cands {
			counts[candKey{path: c.RelPath, kind: c.Kind}]++
		}
		return counts
	}

	capsOff := summarize.DefaultCaps()
	capsOff.Pack.SubtreeDoclinkMax = 0
	capsOff.Pack.SubtreeFaninMax = 64
	capsOff.Pack.SubtreeFaninGrepMax = 0
	gOff := testSummarizeGatherer(t, dir, capsOff)
	resOff, err := gOff.Gather(context.Background(), summarize.Request{Path: "parent", Task: "explain"})
	testutil.FailErr(t, "gather fan-in off", err)

	capsOn := summarize.DefaultCaps()
	capsOn.Pack.SubtreeDoclinkMax = 0
	capsOn.Pack.SubtreeFaninMax = 64
	capsOn.Pack.SubtreeFaninGrepMax = 1
	gOn := testSummarizeGatherer(t, dir, capsOn)
	var literalBatches [][]string
	origLiterals := gOn.access.literals
	gOn.access.literals = func(ctx context.Context, root string, tokens []string, opts sandbox.SurveyOptions, onMatch func(grepMatch)) error {
		literalBatches = append(literalBatches, slices.Clone(tokens))
		return origLiterals(ctx, root, tokens, opts, onMatch)
	}
	resOn, err := gOn.Gather(context.Background(), summarize.Request{Path: "parent", Task: "explain"})
	testutil.FailErr(t, "gather fan-in on", err)

	if resOn.Stats.FaninGrepPasses != 1 || len(literalBatches) != 1 {
		t.Fatalf("expected 1 batched fan-in literals pass, got stats=%d batches=%v", resOn.Stats.FaninGrepPasses, literalBatches)
	}
	beta := fanInImportanceScore(resOn.Importance, "parent/beta")
	alpha := fanInImportanceScore(resOn.Importance, "parent/alpha")
	if beta <= 0 || beta <= alpha {
		t.Fatalf("expected positive beta fan-in > alpha, got beta=%d alpha=%d imp=%+v", beta, alpha, resOn.Importance)
	}
	offMult := multiplicities(resOff.Structure)
	onMult := multiplicities(resOn.Structure)
	if !maps.Equal(offMult, onMult) {
		t.Fatalf("fan-in altered gathered structure multiplicities:\noff=%+v\non=%+v", offMult, onMult)
	}
	if slices.Contains(structureFilePaths(resOn.Structure), "use/u1.go") {
		t.Fatalf("external importer use/u1.go leaked into gathered structure: %v", structureFilePaths(resOn.Structure))
	}
}
