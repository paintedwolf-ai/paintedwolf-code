package repomap_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// A file four times as long takes four times as many steps, whole or broken,
// and an ended request takes none.
func TestWalksVisitEachNodeOnce(t *testing.T) {
	for _, fx := range languageFixtures {
		for name, end := range map[string]string{"whole": "", "broken": "\nx = \"abc"} {
			t.Run(fx.lang+"/"+name, func(t *testing.T) {
				entry := filekind.Detect(t.Context(), filekind.DetectReq{Filename: fx.filename, HeadSample: []byte(fx.src), Mode: filekind.DepthDeep}).Grammar
				visits := func(ctx context.Context, copies int) int {
					text := strings.Repeat(fx.src, copies) + end
					tree, err := tsparse.Parse(t.Context(), entry.Language(), []byte(text), tsparse.Analysis)
					testutil.FailErr(t, "parse", err)
					defer tree.Release()
					return repomap.NodeVisits(ctx, *entry, tree)
				}
				short, long := visits(t.Context(), 16), visits(t.Context(), 64)
				if limit := 5*short + 64; long > limit {
					t.Errorf("visits %d nodes, and %d in a file four times as long", short, long)
				}
				ended, cancel := context.WithCancel(t.Context())
				cancel()
				if count := visits(ended, 16); count != 0 {
					t.Errorf("visits %d nodes after its request ended", count)
				}
			})
		}
	}
}

// Nor does one statement or one line take more than its share, however many
// names it has, in a whole file and in a broken one.
func TestOneStatementIsReadOnce(t *testing.T) {
	for _, tc := range []struct{ file, head, name, between, tail, broken string }{
		{"a.ts", "const ", "a%d = 1", ", ", ";\n", "function (\n"},
		{"a.tsx", "const ", "a%d = 1", ", ", ";\n", "function (\n"},
		{"a.js", "", "function a%d() {}", " ", "\n", "function (\n"},
		{"a.go", "package p\n\nvar ", "a%d", ", ", " int\n", "\nfunc (\n"},
		{"a.go", "package p\n\nconst ", "a%d", ", ", " = f()\n", "\nfunc (\n"},
		{"a.c", "typedef int ", "a%d", ", ", ";\n", "int f(int {\n}\n"},
		{"Makefile", "", "a%d", " ", ":\n\techo\n", "\n)))) ((((\n"},
		{"A.java", "", "@Deprecated class a%d {}", "\n", "\n", "class {\n"},
	} {
		for state, end := range map[string]string{"whole": "", "broken": tc.broken} {
			t.Run(tc.file+"/"+strings.TrimSpace(tc.head)+"/"+state, func(t *testing.T) {
				read := func(count int) (visits, bytes, names int) {
					list := make([]string, count)
					for i := range list {
						list[i] = fmt.Sprintf(tc.name, i)
					}
					text := []byte(tc.head + strings.Join(list, tc.between) + tc.tail + end)
					entry := filekind.Detect(t.Context(), filekind.DetectReq{Filename: tc.file, HeadSample: text, Mode: filekind.DepthDeep}).Grammar
					tree, err := tsparse.Parse(t.Context(), entry.Language(), text, tsparse.Analysis)
					testutil.FailErr(t, "parse", err)
					defer tree.Release()
					if tree.RootNode().HasErrorOrMissing() != (end != "") {
						t.Fatalf("the text must be %s", state)
					}
					facts, err := repomap.AnalyzeTree(t.Context(), *entry, tree)
					testutil.FailErr(t, "read definitions", err)
					return repomap.NodeVisits(t.Context(), *entry, tree), repomap.LineReads(facts, text), len(facts.Definitions)
				}
				visits, bytes, few := read(16)
				moreVisits, moreBytes, many := read(64)
				if few != 16 || many != 64 {
					t.Errorf("%d of 16 and %d of 64 names count", few, many)
				}
				if moreVisits > 5*visits+64 || moreBytes > 5*bytes+64 {
					t.Errorf("visits %d nodes and reads %d bytes for 16 names, and %d and %d for 64", visits, bytes, moreVisits, moreBytes)
				}
			})
		}
	}
}
