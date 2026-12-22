package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const promptsPkg = "github.com/lycaon/lycaon/internal/prompts"

// readerFactsDoors are the one place each way into a reader's raw facts may
// appear: buildReaderFacts builds and projects them, and Vars merges them
// with occurrence data.
var readerFactsMethodDoors = map[invariants.Identity]string{
	{Pkg: promptsPkg, Recv: "Reader", Name: "Facts"}:    "internal/prompts/reader_facts_vocab.go:Vars",
	{Pkg: promptsPkg, Recv: "ReaderFacts", Name: "Map"}: "internal/prompts/reader_facts.go:buildReaderFacts",
}

var readerFactsMethodTargets = []invariants.Identity{
	{Pkg: promptsPkg, Recv: "Reader", Name: "Facts"},
	{Pkg: promptsPkg, Recv: "ReaderFacts", Name: "Map"},
}

const readerFactsLitDoor = "internal/prompts/reader_facts.go:buildReaderFacts"

var readerFacts = []invariants.Invariant{{
	// Template variables are built by prompts.Vars, which rejects occurrence
	// data that would shadow a reader fact. Reading the raw facts anywhere
	// else renders a template without that check.
	Name:    "prompt-vars-through-vars",
	Claim:   "Template variables are built by prompts.Vars, which rejects occurrence data that would shadow a reader fact.",
	Anchors: []invariants.Anchor{invariants.Func("internal/prompts", "Vars"), invariants.Func("internal/prompts", "buildReaderFacts"), invariants.Decl("internal/prompts", "Reader.Facts"), invariants.Decl("internal/prompts", "ReaderFacts.Map")},
	Check: func(r *invariants.Run) {
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				r.RefsTo(f, syntax[i], func(ref invariants.Reference) {
					door := readerFactsMethodDoors[ref.Object]
					if f.Site(ref.Pos) == door {
						return
					}
					r.ReportAt(ref.Pos, f.Site(ref.Pos), "%s outside %s; build template variables with prompts.Vars", ref.Object, door)
				}, readerFactsMethodTargets...)
				ast.Inspect(syntax[i], func(n ast.Node) bool {
					lit, ok := n.(*ast.CompositeLit)
					if !ok {
						return true
					}
					named, ok := types.Unalias(pkg.Info.TypeOf(lit)).(*types.Named)
					if !ok || named.Obj().Pkg() == nil {
						return true
					}
					if named.Obj().Pkg().Path() != promptsPkg || named.Obj().Name() != "ReaderFacts" {
						return true
					}
					if f.Site(lit.Pos()) == readerFactsLitDoor {
						return true
					}
					r.ReportAt(lit.Pos(), f.Site(lit.Pos()), "%s.ReaderFacts{} outside %s; build template variables with prompts.Vars", promptsPkg, readerFactsLitDoor)
					return true
				})
			}
		}
	},
}}
