package forbiddencalls

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const promptsPkg = "github.com/lycaon/lycaon/internal/prompts"

var readerFactsMethodTargets = []invariants.Identity{
	{Pkg: promptsPkg, Recv: "Reader", Name: "Facts"},
	{Pkg: promptsPkg, Recv: "ReaderPublisher", Name: "Project"},
}

var readerFacts = []invariants.Invariant{{
	Name:    "prompt-vars-through-vars",
	Claim:   "Template variables are built by prompts.Vars, which rejects occurrence data that would shadow a reader fact.",
	Anchors: []invariants.Anchor{invariants.Func("internal/prompts", "Vars"), invariants.Func("internal/prompts", "buildReaderFacts"), invariants.Decl("internal/prompts", "Reader.Facts"), invariants.Decl("internal/prompts", "ReaderPublisher.Project")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/prompts/reader_facts_vocab.go:Vars:Reader.Facts", Reason: "merges raw reader facts while guarding against occurrence shadowing"},
		{Call: "check", Finding: "violation", Key: "internal/prompts/reader_facts.go:buildReaderFacts:ReaderPublisher.Project", Reason: "projects the completed facts into template variables"},
	},
	Check: func(r *invariants.Run) {
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				r.RefsTo(f, syntax[i], func(ref invariants.Reference) {
					key := f.Site(ref.Pos) + ":" + ref.Object.Recv + "." + ref.Object.Name
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: key}, "uses %s directly; build template variables with prompts.Vars", ref.Object)
				}, readerFactsMethodTargets...)
			}
		}
	},
}}
