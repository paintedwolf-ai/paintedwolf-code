package gotreesitter

import "testing"

// A version that joins another takes the better score, at its top and below,
// and a later pop goes on from there, whichever of the two came first.
func TestJoinedVersionsKeepTheBetterScore(t *testing.T) {
	const same = Symbol(3)
	for _, scores := range [][2]int32{{1, 6}, {6, 1}} {
		for _, above := range []bool{false, true} {
			var owner gssScratch
			arena := newNodeArena(arenaClassFull)
			scratch := glrMergeScratch{language: &Language{}, packedGSSVersionOrderActive: true, gssOwner: &owner, arena: arena}
			leaf := func(symbol Symbol, start uint32, score int32) *Node {
				n := newLeafNodeInArena(arena, symbol, true, start, start+1, Point{Column: start}, Point{Column: start + 1})
				n.dynamicPrecedence, n.rawShape = score, rawShapeZeroChildRef
				return n
			}
			base := owner.allocNode(stackEntry{state: 1}, nil, 1)
			version := func(score int32) glrStack {
				s := glrStack{gss: gssStack{head: base}, score: int(score)}
				s.gss.push(2, leaf(same, 0, score), &owner)
				if above {
					s.gss.push(4, leaf(same+1, 1, 0), &owner)
				}
				s.byteOffset = s.gss.byteOffset()
				return s
			}
			first, second := version(scores[0]), version(scores[1])
			if !gssMainMergeWithScratch(&scratch, &first, &second) {
				t.Fatalf("scores %v did not join", scores)
			}
			below := first.gss.head
			if above {
				below = below.prev
			}
			if first.score != 6 || below.score != 6 {
				t.Errorf("scores %v, above %v: version %d, shared node %d, want 6", scores, above, first.score, below.score)
			}
		}
	}
}

func TestStackTokenRestoresTheSharedToken(t *testing.T) {
	shared, tok := Token{Symbol: 1}, Token{Symbol: 1}
	var own stackToken
	own.give(&tok, Token{Symbol: 2})
	own.give(&tok, Token{Symbol: 3})
	if tok.Symbol != 3 {
		t.Fatalf("version reads %d, want its latest reading", tok.Symbol)
	}
	own.restore(&tok)
	own.restore(&tok)
	if tok != shared {
		t.Fatalf("next version reads %+v, want %+v", tok, shared)
	}
}
