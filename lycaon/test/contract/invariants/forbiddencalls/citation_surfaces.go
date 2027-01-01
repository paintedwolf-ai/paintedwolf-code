package forbiddencalls

import (
	"go/ast"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var citationSurfaces = []invariants.Invariant{{
	Name:  "citation-resolution-callers-are-registered-surfaces",
	Claim: "Citation resolution runs only at registered surfaces and documented exceptions.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/evidence", "Resolve"),
		invariants.Func("internal/evidence", "ResolveObservation"),
		invariants.Func("internal/citationmd", "Parse"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/citationmd/present.go", Reason: "PlainLabel parses the label to remove protocol nodes and neutralize links"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/evaluate_worker_citations.go", Reason: "resolves evidence for worker citations"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/closeout_finding_outcome.go", Reason: "decides a citation that names a file alone, for the final answer and the worker report"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/finding_grounding.go", Reason: "checks the evidence cited by a finding"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/closeout_draft.go", Reason: "parses the draft closeout before publication"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/closeout_read.go", Reason: "reads the published closeout citation structure"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/mid_turn_note.go", Reason: "validates citation syntax in mid-turn notes"},
		{Call: "check", Finding: "violation", Key: "internal/llm/curator_impl.go",
			Reason: "context-curation selector, not an agent-facing citation surface; filters to matched or excerpt-less traced lines and materializes observed bytes",
		},
		{Call: "check", Finding: "violation", Key: "internal/guidance/closeout_present_markdown.go",
			Reason: "presentation renderer rewriting already-validated synthesis Markdown into display links",
		},
		{Call: "check", Finding: "violation", Key: "internal/coordinator/guard/finish_guard.go",
			Reason: "finish guard projecting Markdown narrative to detect empty-text responses",
		},
		{Call: "check", Finding: "violation", Key: "internal/coordinator/promptloop/ledger_closeout_emit.go",
			Reason: "host-assembled closeout extracting observed URLs from synthesis Markdown",
		},
		{Call: "check", Finding: "violation", Key: "internal/coordinator/promptloop/provisional_turn.go",
			Reason: "provisional turn projecting citation nodes out of streamed assistant text",
		},
		{Call: "check", Finding: "violation", Key: "internal/session/policyfacts/reproduced_source.go",
			Reason: "policy fact extractor reading code-fence spans for reproduced-source detection",
		},
	},
	Check: func(r *invariants.Run) {
		targets := []invariants.Identity{
			{Pkg: "github.com/lycaon/lycaon/internal/evidence", Name: "Resolve"},
			{Pkg: "github.com/lycaon/lycaon/internal/evidence", Name: "ResolveObservation"},
			{Pkg: "github.com/lycaon/lycaon/internal/citationmd", Name: "Parse"},
		}
		calls := 0
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				calls++
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "%s called outside registered citation surfaces; exempt the file with the reason it reads citations", ref.Object)
			}, targets...)
		}
		r.Expect(calls, "calls to citation resolution entry points")
	},
}, {
	// A caller that accepts a reference and never asks about it, or spells a verdict as
	// a string, is not seen here.
	Name:    "citation-verdicts-come-from-the-resolver",
	Claim:   "Only the resolver, and the named proofs that go beyond one record, declare a citation supported.",
	Anchors: citationGrantAnchors(),
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/guidance/citation_range.go:applyCitationRange", Reason: "checks a supported citation again over its whole range and only weakens the verdict"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/citation_range.go:countedCoordinate", Reason: "checks a supported line against the delivery and only weakens the verdict"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/host_bind_citation.go:bindLooseCitation", Reason: "finds the one record that holds the quoted text when the handle is unknown"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/evaluate_worker_citations.go:resolveWorkerFindingCitationExact", Reason: "reads the quoted line in the file when no record holds it"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/evaluate_worker_citations.go:observationOfQuotedPlace", Reason: "the resolver matched the quoted text at its line in another record, and bound is the weaker verdict that says so"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/cited_place.go:observationOfSameContent", Reason: "another reading of the same file, equal by its whole digest, showed the cited lines"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/cited_place.go:linesOfOwnWrite", Reason: "the file still has the digest that the session's own recorded write stored, and the line is in it"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/evaluate_worker_citations.go:resolveBareHandleCitation", Reason: "a handle alone names a whole record, which the ledger holds or does not"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/evaluate_worker_citations.go:resolveWorkerFindingCitations", Reason: "a listed file is reported as an advisory beside the verdict"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/closeout_draft_resolve.go:ResolveDraftCitations", Reason: "an artifact is supported by being presentable; it has no path or line to resolve"},
	},
	Check: func(r *invariants.Run) {
		var grants []invariants.Identity
		for _, name := range citationGrants {
			grants = append(grants, invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/evidence", Name: name})
		}
		uses := 0
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			compared := comparedOperands(f.Syntax())
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				uses++
				if f.Pkg == "github.com/lycaon/lycaon/internal/evidence" || compared[ref.Node] {
					return
				}
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "declares %s; ask evidence.Resolve or evidence.ResolveObservation and use its verdict", ref.Object)
			}, grants...)
		}
		r.Expect(uses, "uses of the verdicts that support a citation")
	},
}, {
	// Roots left empty in a variable and filled later, or never, are not seen here.
	Name:  "citation-roots-name-every-folder",
	Claim: "A citation is resolved against every folder of the project, so the folder a file is in does not decide whether it counts.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/evidence", "CitationRoots.Roots"),
		invariants.Decl("internal/evidence", "CitationRoots.ProjectDir"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/coordinator/promptloop/citation_roots.go:(*promptContext).citationRoots", Reason: "a session without a project has its own folder only"},
		{Call: "check", Finding: "violation", Key: "internal/guidance/ledgertest/fixture.go:BuildFromMessages", Reason: "the fixture has one folder"},
		{Call: "check", Finding: "violation", Key: "internal/llm/curator_impl.go:resolveSelections", Reason: "chooses lines for a summary of one folder; a selection it cannot place is dropped, never accepted"},
	},
	Check: func(r *invariants.Run) {
		literals := 0
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			types := map[ast.Node]*ast.CompositeLit{}
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if lit, ok := n.(*ast.CompositeLit); ok && lit.Type != nil {
					types[lit.Type] = lit
				}
				return true
			})
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				lit := types[ref.Node]
				if lit == nil {
					return
				}
				literals++
				if fields := literalFields(lit); fields["ProjectDir"] && !fields["Roots"] {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "names one folder; pass the roots of the session, or a file of another attached folder is refused")
				}
			}, invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/evidence", Name: "CitationRoots"})
		}
		r.Expect(literals, "citation roots")
	},
}}

// citationGrants are the verdicts evidence.Verdict.Grounded accepts.
var citationGrants = []string{"VerdictMatched", "VerdictTraced", "VerdictBound"}

func citationGrantAnchors() []invariants.Anchor {
	anchors := []invariants.Anchor{invariants.Func("internal/evidence", "Verdict.Grounded")}
	for _, name := range citationGrants {
		anchors = append(anchors, invariants.Decl("internal/evidence", name))
	}
	return anchors
}

// comparedOperands holds the operands of comparisons and switch cases, which read a
// value rather than give one.
func comparedOperands(file *ast.File) map[ast.Node]bool {
	out := map[ast.Node]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.BinaryExpr:
			out[v.X], out[v.Y] = true, true
		case *ast.CaseClause:
			for _, expr := range v.List {
				out[expr] = true
			}
		}
		return true
	})
	return out
}

func literalFields(lit *ast.CompositeLit) map[string]bool {
	fields := map[string]bool{}
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok {
				fields[key.Name] = true
			}
		}
	}
	return fields
}
