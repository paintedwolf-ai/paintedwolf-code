package guidance_test

import (
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

func coordinatorCloseoutCitationSurface() citationSurface {
	return citationSurface{
		Name: "coordinator_closeout",
		EvalCitation: func(roots evidence.CitationRoots, ev evidence.Ledger, c surfaceCitation) surfaceVerdict {
			opts := guidance.DraftParseOptions(roots, ev)
			draft := guidance.ParseCloseoutDraft("Verified behavior "+formatMarkdownCitation(c)+".", opts)
			if len(draft.Issues) > 0 {
				return surfaceVerdict{Applicable: true, Grounded: false, Code: policycode.CitationSyntaxInvalid.String()}
			}
			resolved := guidance.ResolveDraftCitations(roots, "implement_investigate", draft, guidance.CloseoutEvidence{Ledger: ev}, nil)
			eval := guidance.EvaluateDraftCitations(draft, resolved)
			return surfaceVerdict{Applicable: true, Grounded: eval.Code == "" && draft.CitationCount() > 0, Code: eval.Code}
		},
		EvalRawInput: func(roots evidence.CitationRoots, ev evidence.Ledger, raw string) rawClaimOutcome {
			opts := guidance.DraftParseOptions(roots, ev)
			if guidance.IsBareJSONResponse(raw) {
				return rawClaimOutcome{RefusalCode: policycode.CitationSyntaxInvalid.String()}
			}
			read := guidance.ReadCloseoutReport(raw, guidance.RetainedCloseout{}, false, opts, nil)
			if len(read.RepairDefects) > 0 {
				return rawClaimOutcome{RefusalCode: policycode.CitationRepairInvalid.String()}
			}
			if len(read.Draft.Issues) > 0 {
				return rawClaimOutcome{RefusalCode: policycode.CitationSyntaxInvalid.String()}
			}
			if read.Draft.CitationCount() > 0 {
				return rawClaimOutcome{ParsedCitations: read.Draft.CitationCount()}
			}
			if citationmd.Narrative(read.Draft.Parsed) == "" {
				return rawClaimOutcome{ParsedCitations: 0, RefusalCode: ""}
			}
			return rawClaimOutcome{RefusalCode: guidance.CloseoutCitationsRequiredCode("implement_investigate")}
		},
	}
}

func midTurnNoteCitationSurface() citationSurface {
	return citationSurface{
		Name: "mid_turn_note",
		EvalCitation: func(roots evidence.CitationRoots, ev evidence.Ledger, c surfaceCitation) surfaceVerdict {
			audit := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{
				Text:              "Observed detail " + formatMarkdownCitation(c) + ".",
				Roots:             roots,
				SurfaceID:         "implement_investigate",
				Evidence:          guidance.CloseoutEvidence{Ledger: ev},
				CitationsRequired: true,
			})
			return surfaceVerdict{Applicable: true, Grounded: audit.Outcome == guidance.MidTurnPublish, Code: audit.Code}
		},
		EvalRawInput: func(roots evidence.CitationRoots, ev evidence.Ledger, raw string) rawClaimOutcome {
			audit := guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{
				Text:              raw,
				Roots:             roots,
				SurfaceID:         "implement_investigate",
				Evidence:          guidance.CloseoutEvidence{Ledger: ev},
				CitationsRequired: true,
			})
			if audit.Outcome == guidance.MidTurnWithhold {
				return rawClaimOutcome{RefusalCode: audit.Code}
			}
			opts := guidance.DraftParseOptions(roots, ev)
			draft := guidance.ParseCloseoutDraft(raw, opts)
			return rawClaimOutcome{ParsedCitations: draft.CitationCount()}
		},
	}
}

func workerReportCitationSurface() citationSurface {
	return citationSurface{
		Name: "worker_report",
		EvalCitation: func(roots evidence.CitationRoots, ev evidence.Ledger, c surfaceCitation) surfaceVerdict {
			eval := guidance.EvaluateWorkerCitations(
				roots,
				[]guidance.WorkerFindingInput{{
					Evidence: c.Handle,
					Path:     c.Path,
					Line:     c.Line,
					Excerpt:  c.Excerpt,
				}},
				nil,
				guidance.WorkerNarrativeInput{Brief: "Checked claim."},
				ev,
			)
			return surfaceVerdict{Applicable: true, Grounded: eval.Code == "", Code: eval.Code}
		},
		EvalRawInput: func(roots evidence.CitationRoots, ev evidence.Ledger, raw string) rawClaimOutcome {
			eval := guidance.EvaluateWorkerCitations(
				roots,
				[]guidance.WorkerFindingInput{{Path: raw}},
				nil,
				guidance.WorkerNarrativeInput{Brief: "Checked claim."},
				ev,
			)
			if eval.Code != "" {
				return rawClaimOutcome{RefusalCode: eval.Code}
			}
			grounded := 0
			for _, r := range eval.Resolutions {
				if r.Verdict.Grounded() {
					grounded++
				}
			}
			return rawClaimOutcome{ParsedCitations: grounded}
		},
	}
}

func recordFindingCitationSurface() citationSurface {
	return citationSurface{
		Name: "record_finding_ref",
		EvalCitation: func(roots evidence.CitationRoots, ev evidence.Ledger, c surfaceCitation) surfaceVerdict {
			ref, ok := formatFindingRef(c)
			if !ok {
				return surfaceVerdict{Applicable: false}
			}
			eval := guidance.EvaluateFindingSummary(roots, "Observed finding.", ref, ev)
			return surfaceVerdict{Applicable: true, Grounded: eval.Grounded && eval.Code.IsZero(), Code: eval.Code.String()}
		},
		EvalRawInput: func(roots evidence.CitationRoots, ev evidence.Ledger, raw string) rawClaimOutcome {
			eval := guidance.EvaluateFindingSummary(roots, "Observed finding.", raw, ev)
			if !eval.Code.IsZero() {
				return rawClaimOutcome{RefusalCode: eval.Code.String()}
			}
			// If non-empty ref was accepted without error, verify it actually bound
			// to an observed citation rather than being silently dropped as nil.
			ref := strings.TrimSpace(raw)
			if ref != "" {
				if _, ok := evidence.ResolveHandle(ev, ref); ok {
					return rawClaimOutcome{ParsedCitations: 1}
				}
				if ev.URLSeen(ref) {
					return rawClaimOutcome{ParsedCitations: 1}
				}
				if p, _, ok := evidence.SplitPathLineToken(ref); ok && evidence.LedgerPathKey(roots, p, ev.ByPath) != "" {
					return rawClaimOutcome{ParsedCitations: 1}
				}
			}
			return rawClaimOutcome{ParsedCitations: 0, RefusalCode: ""}
		},
	}
}

func submitVerdictCitationSurface() citationSurface {
	return citationSurface{
		Name: "submit_verdict",
		EvalCitation: func(roots evidence.CitationRoots, ev evidence.Ledger, c surfaceCitation) surfaceVerdict {
			eval := guidance.EvaluateVerdictGrounding(
				roots,
				guidance.CloseoutEvidence{Ledger: ev},
				[]api.CitationGroundingCitedEvidence{{
					Handle:  c.Handle,
					Path:    c.Path,
					Line:    c.Line,
					Excerpt: c.Excerpt,
				}},
				nil,
				nil,
			)
			return surfaceVerdict{Applicable: true, Grounded: eval.Code.IsZero(), Code: eval.Code.String()}
		},
		EvalRawInput: func(roots evidence.CitationRoots, ev evidence.Ledger, raw string) rawClaimOutcome {
			eval := guidance.EvaluateVerdictGrounding(
				roots,
				guidance.CloseoutEvidence{Ledger: ev},
				[]api.CitationGroundingCitedEvidence{{Path: raw}},
				nil,
				nil,
			)
			if !eval.Code.IsZero() {
				return rawClaimOutcome{RefusalCode: eval.Code.String()}
			}
			return rawClaimOutcome{ParsedCitations: len(eval.Grounding.CitedEvidence)}
		},
	}
}

func workflowRunReportCitationSurface() citationSurface {
	return citationSurface{
		Name: "workflow_run_report",
		EvalCitation: func(roots evidence.CitationRoots, ev evidence.Ledger, c surfaceCitation) surfaceVerdict {
			doc := guidance.WorkflowRunReportDocument{
				Headline: "Workflow report",
				Summary:  "Report summary.",
				Findings: []guidance.CoordinatorFinding{{
					ID:    "F1",
					Title: "Finding",
					Where: []guidance.CoordinatorCitedEvidence{{
						Evidence: c.Handle,
						Path:     c.Path,
						Line:     c.Line,
						Excerpt:  c.Excerpt,
					}},
				}},
			}
			payload, err := json.Marshal(doc)
			if err != nil {
				panic(err)
			}
			raw := "Workflow narrative.\n\n```json\n" + string(payload) + "\n```"
			opts := guidance.DraftParseOptions(roots, ev)
			read := guidance.ReadCloseoutReport(raw, guidance.RetainedCloseout{}, true, opts, nil)
			if issue, ok := guidance.ReportFenceUnreadable(read.Unread); ok {
				return surfaceVerdict{Applicable: true, Grounded: false, Code: issue.Code.String()}
			}
			resolved := guidance.ResolveDraftCitations(roots, "synthesis", read.Draft, guidance.CloseoutEvidence{Ledger: ev}, nil)
			eval := guidance.EvaluateDraftCitations(read.Draft, resolved)
			return surfaceVerdict{Applicable: true, Grounded: eval.Code == "" && read.Draft.CitationCount() > 0, Code: eval.Code}
		},
		EvalRawInput: func(roots evidence.CitationRoots, ev evidence.Ledger, raw string) rawClaimOutcome {
			opts := guidance.DraftParseOptions(roots, ev)
			read := guidance.ReadCloseoutReport(raw, guidance.RetainedCloseout{}, true, opts, nil)
			if issue, ok := guidance.ReportFenceUnreadable(read.Unread); ok {
				return rawClaimOutcome{RefusalCode: issue.Code.String()}
			}
			if len(read.RepairDefects) > 0 {
				return rawClaimOutcome{RefusalCode: policycode.CitationRepairInvalid.String()}
			}
			if len(read.Draft.Issues) > 0 {
				return rawClaimOutcome{RefusalCode: policycode.CitationSyntaxInvalid.String()}
			}
			if read.Draft.CitationCount() > 0 {
				return rawClaimOutcome{ParsedCitations: read.Draft.CitationCount()}
			}
			if citationmd.Narrative(read.Draft.Parsed) == "" {
				return rawClaimOutcome{ParsedCitations: 0, RefusalCode: ""}
			}
			return rawClaimOutcome{RefusalCode: guidance.CloseoutCitationsRequiredCode("synthesis")}
		},
	}
}

func repairDirectiveCitationSurface() citationSurface {
	return citationSurface{
		Name: "repair_directive",
		EvalCitation: func(roots evidence.CitationRoots, ev evidence.Ledger, c surfaceCitation) surfaceVerdict {
			opts := guidance.DraftParseOptions(roots, ev)
			initial := guidance.ParseCloseoutDraft("Verified behavior [read#999].", opts)
			retained := guidance.RetainedCloseout{
				Active:    true,
				Draft:     initial,
				RepairIDs: map[string]int{"c1": 1},
			}
			tok := strings.TrimSuffix(strings.TrimPrefix(formatMarkdownCitation(c), "["), "]")
			repairInput := "[cite: c1 => " + tok + "]"
			read := guidance.ReadCloseoutReport(repairInput, retained, false, opts, nil)
			if len(read.RepairDefects) > 0 {
				return surfaceVerdict{Applicable: true, Grounded: false, Code: policycode.CitationRepairInvalid.String()}
			}
			if len(read.Draft.Issues) > 0 {
				return surfaceVerdict{Applicable: true, Grounded: false, Code: policycode.CitationSyntaxInvalid.String()}
			}
			resolved := guidance.ResolveDraftCitations(roots, "implement_investigate", read.Draft, guidance.CloseoutEvidence{Ledger: ev}, nil)
			eval := guidance.EvaluateDraftCitations(read.Draft, resolved)
			return surfaceVerdict{Applicable: true, Grounded: eval.Code == "" && read.Draft.CitationCount() > 0, Code: eval.Code}
		},
		EvalRawInput: func(roots evidence.CitationRoots, ev evidence.Ledger, raw string) rawClaimOutcome {
			opts := guidance.DraftParseOptions(roots, ev)
			initial := guidance.ParseCloseoutDraft("Verified behavior [read#999].", opts)
			retained := guidance.RetainedCloseout{
				Active:    true,
				Draft:     initial,
				RepairIDs: map[string]int{"c1": 1},
			}
			read := guidance.ReadCloseoutReport(raw, retained, false, opts, nil)
			if len(read.RepairDefects) > 0 {
				return rawClaimOutcome{RefusalCode: policycode.CitationRepairInvalid.String()}
			}
			// Check whether the repair directive actually parsed a repair or citation.
			next := guidance.ParseCloseoutDraft(raw, opts)
			if next.HasRepairDirective() || next.CitationCount() > 0 {
				return rawClaimOutcome{ParsedCitations: max(1, next.CitationCount())}
			}
			if len(next.Issues) > 0 {
				// Malformed node was parsed as an issue; if ReadCloseoutReport
				// returned zero RepairDefects, it was silently dropped!
				return rawClaimOutcome{ParsedCitations: 0, RefusalCode: ""}
			}
			if citationmd.Narrative(next.Parsed) == "" {
				return rawClaimOutcome{ParsedCitations: 0, RefusalCode: ""}
			}
			return rawClaimOutcome{RefusalCode: policycode.CitationRepairInvalid.String()}
		},
	}
}
