package forbiddencalls

import (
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
}}
