package gotreesitter

import "testing"

func TestClearHasErrorIfRangeCoveredKeepsErrorWhenSourceOmitted(t *testing.T) {
	arena := newNodeArena(arenaClassFull)
	defer arena.Release()

	// Complete coverage with only whitespace and comments between children clears hasError.
	cleanSrc := []byte("a /* c */ b // tail\n")
	c1 := arena.allocNode()
	c1.symbol, c1.startByte, c1.endByte = 1, 0, 1
	c2 := arena.allocNode()
	c2.symbol, c2.startByte, c2.endByte = 2, 10, 11
	cleanParent := newParentNodeInArena(arena, 3, true, []*Node{c1, c2}, nil, 0)
	cleanParent.setHasError(true)
	if !clearHasErrorIfRangeCovered(cleanParent, cleanSrc, 0, uint32(len(cleanSrc))) || cleanParent.HasError() {
		t.Fatalf("clean range with only whitespace/comments should clear hasError")
	}

	// Omitted code in a gap between children (e.g. skipped C# or Scala member) keeps hasError.
	gapSrc := []byte("{ void ok() {} var dropped = 1; }")
	openBrace := arena.allocNode()
	openBrace.symbol, openBrace.startByte, openBrace.endByte = 1, 0, 1
	okMember := arena.allocNode()
	okMember.symbol, okMember.startByte, okMember.endByte = 2, 2, 14
	closeBrace := arena.allocNode()
	closeBrace.symbol, closeBrace.startByte, closeBrace.endByte = 3, uint32(len(gapSrc)-1), uint32(len(gapSrc))
	gapParent := newParentNodeInArena(arena, 4, true, []*Node{openBrace, okMember, closeBrace}, nil, 0)
	gapParent.setHasError(true)
	if clearHasErrorIfRangeCovered(gapParent, gapSrc, 0, uint32(len(gapSrc))) || !gapParent.HasError() {
		t.Fatalf("omitted code in gap must keep hasError=true")
	}

	// Omitted trailing declaration (e.g. Swift second top-level declaration) keeps hasError.
	tailSrc := []byte("let a = 1\nlet b = 2\n")
	firstDecl := arena.allocNode()
	firstDecl.symbol, firstDecl.startByte, firstDecl.endByte = 1, 0, 9
	tailParent := newParentNodeInArena(arena, 2, true, []*Node{firstDecl}, nil, 0)
	tailParent.setHasError(true)
	if clearHasErrorIfRangeCovered(tailParent, tailSrc, 0, uint32(len(tailSrc))) || !tailParent.HasError() {
		t.Fatalf("omitted trailing declaration must keep hasError=true")
	}
}

func TestAttachResultRootExtraSplitMarksErrorOnErrorExtra(t *testing.T) {
	arena := newNodeArena(arenaClassFull)
	defer arena.Release()

	root := arena.allocNode()
	root.symbol, root.startByte, root.endByte = 1, 0, 5
	root.setHasError(false)

	errExtra := arena.allocNode()
	errExtra.symbol = errorSymbol
	errExtra.startByte, errExtra.endByte = 5, 10
	errExtra.setHasError(true)

	split := resultRootExtraSplit{
		allExtras:     []*Node{errExtra},
		visibleExtras: []*Node{errExtra},
	}
	attachResultRootExtraSplit(root, split, arena)
	if !root.HasError() {
		t.Fatalf("attachResultRootExtraSplit extended root over error extra without setting hasError")
	}
	if root.endByte != 10 {
		t.Fatalf("root.endByte = %d, want 10", root.endByte)
	}
}
