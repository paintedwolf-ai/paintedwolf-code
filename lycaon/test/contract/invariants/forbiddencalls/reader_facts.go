package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const promptsPkg = "github.com/lycaon/lycaon/internal/prompts"

var readerFactsMethodTargets = []invariants.Identity{
	{Pkg: promptsPkg, Recv: "Reader", Name: "Facts"},
	{Pkg: promptsPkg, Recv: "ReaderFacts", Name: "Map"},
}

var readerFacts = []invariants.Invariant{{
	// Template variables are built by prompts.Vars, which rejects occurrence
	// data that would shadow a reader fact. Reading the raw facts anywhere
	// else renders a template without that check.
	Name:    "prompt-vars-through-vars",
	Claim:   "Template variables are built by prompts.Vars, which rejects occurrence data that would shadow a reader fact.",
	Anchors: []invariants.Anchor{invariants.Func("internal/prompts", "Vars"), invariants.Func("internal/prompts", "buildReaderFacts"), invariants.Decl("internal/prompts", "Reader.Facts"), invariants.Decl("internal/prompts", "ReaderFacts.Map")},
	Exempt: []invariants.Exemption{
		{Key: "internal/prompts/reader_facts_vocab.go:Vars:Reader.Facts", Reason: "merges raw reader facts while guarding against occurrence shadowing"},
		{Key: "internal/prompts/reader_facts.go:buildReaderFacts:ReaderFacts.Map", Reason: "projects the completed facts into template variables"},
		{Key: "internal/prompts/reader_facts.go:buildReaderFacts:ReaderFacts{}", Reason: "builds the canonical reader facts"},
	},
	Check: func(r *invariants.Run) {
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				r.RefsTo(f, syntax[i], func(ref invariants.Reference) {
					key := f.Site(ref.Pos) + ":" + ref.Object.Recv + "." + ref.Object.Name
					r.ReportAt(ref.Pos, key, "uses %s directly; build template variables with prompts.Vars", ref.Object)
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
					r.ReportAt(lit.Pos(), f.Site(lit.Pos())+":ReaderFacts{}", "constructs ReaderFacts outside buildReaderFacts; build template variables with prompts.Vars")
					return true
				})
			}
		}
	},
}}
