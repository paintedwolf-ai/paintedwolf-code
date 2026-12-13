package summarize

import (
	"fmt"
	"testing"
)

// Synthetic "+N more" rows are told apart from real children by their flag,
// whatever the path text, including real paths that start with "+".
func TestRollupRowsIdentifiedByFlag(t *testing.T) {
	for _, path := range []string{"src", "+page.svelte", "+layout", "+6 more", "+", "a+b"} {
		for _, rollup := range []bool{false, true} {
			name := fmt.Sprintf("%q rollup=%v", path, rollup)
			node := &SubtreeNode{Path: path, Kind: SubtreeKindDir, RollupOnly: rollup, Rollup: rollup}
			if rollup {
				node.RollupChildren = 3
			}

			kept, tail := splitFanoutChildren([]*SubtreeNode{node}, 0)
			if (len(kept) == 1) == rollup || (len(tail) == 1) != rollup {
				t.Errorf("%s: split kept %d, tail %d", name, len(kept), len(tail))
			}

			idx := newStructureIndex([]StructureCandidate{{RelPath: path + "/x.go", Kind: StructureKindFile}})
			if got := idx.forNode(node); (len(got) == 1) == rollup {
				t.Errorf("%s: structure under node = %d rows", name, len(got))
			}

			row := rollupRow(node)
			if row.Rollup != rollup {
				t.Errorf("%s: skeleton row rollup = %v", name, row.Rollup)
			}
			if acts := nextActionsFromRollupSkeleton(ContextPack{Skeleton: []PackSymbol{row}}); (len(acts) == 1) == rollup {
				t.Errorf("%s: zoom candidates = %d", name, len(acts))
			}

			action := drillNextAction(node, "parent")
			if want := map[bool]string{false: path, true: "parent"}[rollup]; action.Path != want {
				t.Errorf("%s: drill path = %q, want %q", name, action.Path, want)
			}

			parent := &SubtreeNode{Path: "parent", Children: []*SubtreeNode{node, {Path: "z", Kind: SubtreeKindDir}}}
			banded := false
			for _, c := range ContentionBandChildren(parent) {
				banded = banded || c == node
			}
			if banded == rollup {
				t.Errorf("%s: in contention band = %v", name, banded)
			}

			pack := &ContextPack{}
			real := &SubtreeNode{Path: "real", Kind: SubtreeKindDir}
			_, next := emitFanoutTail(parent, []*SubtreeNode{real, node}, DefaultCaps(), 1<<20, pack, &CuratorStats{}, 0, nil)
			wantMore := 2
			if rollup {
				wantMore = 4
			}
			if len(pack.Skeleton) != 1 || !pack.Skeleton[0].Rollup || pack.Skeleton[0].Path != fmt.Sprintf("+%d more", wantMore) {
				t.Errorf("%s: tail row = %+v, want +%d more", name, pack.Skeleton, wantMore)
			}
			if len(next) != 1 || next[0].Path != "parent" {
				t.Errorf("%s: tail action = %+v", name, next)
			}
		}
	}
}

// A window is inline exactly when its candidate is supplied content; a source
// path named like the inline label stays a file.
func TestWindowInlineFollowsCandidateKind(t *testing.T) {
	for _, kind := range []string{StructureKindFile, StructureKindInline} {
		for _, path := range []string{"inline", "inline#2", "inline.go", "src/a.go"} {
			d := DefinitionItem{RelPath: path, Kind: "func", Name: "f", Line: 1, FileKind: kind, Head: "func f() {}", StartLine: 1}
			w, ok := symbolWindowLines(d, 5, nil)
			if !ok || w.Inline != (kind == StructureKindInline) {
				t.Errorf("%s %q: window inline = %v (ok %v)", kind, path, w.Inline, ok)
			}
		}
	}
}
