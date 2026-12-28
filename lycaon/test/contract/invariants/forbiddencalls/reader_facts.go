package forbiddencalls

import (
	"maps"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const promptsPkg = "github.com/lycaon/lycaon/internal/prompts"

var readerFactsMethodDoors = map[invariants.Identity]string{
	{Pkg: promptsPkg, Recv: "Reader", Name: "Facts"}:            "internal/prompts/reader_facts_vocab.go:Vars",
	{Pkg: promptsPkg, Recv: "ReaderPublisher", Name: "Project"}: "internal/prompts/reader_facts.go:buildReaderFacts",
}

var readerFacts = []invariants.Invariant{{
	// Template variables are built by prompts.Vars, which rejects occurrence
	// data that would shadow a reader fact. Reading the raw facts anywhere
	// else renders a template without that check.
	Name:    "prompt-vars-through-vars",
	Claim:   "Template variables are built by prompts.Vars, which rejects occurrence data that would shadow a reader fact.",
	Anchors: []invariants.Anchor{invariants.Func("internal/prompts", "Vars"), invariants.Func("internal/prompts", "buildReaderFacts"), invariants.Decl("internal/prompts", "Reader.Facts"), invariants.Decl("internal/prompts", "ReaderPublisher.Project")},
	Check: func(r *invariants.Run) {
		targets := slices.Collect(maps.Keys(readerFactsMethodDoors))
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				r.RefsTo(f, syntax[i], func(ref invariants.Reference) {
					door := readerFactsMethodDoors[ref.Object]
					if f.Site(ref.Pos) == door || r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}) {
						return
					}
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "%s outside %s; build template variables with prompts.Vars", ref.Object, door)
				}, targets...)

			}
		}
	},
}}
