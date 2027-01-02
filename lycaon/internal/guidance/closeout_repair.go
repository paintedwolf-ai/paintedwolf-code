package guidance

import (
	"cmp"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/toolreach"
)

const citationRepairSampleCap = 8

type citationRepairObservation struct {
	Evidence     string `json:"evidence"`
	Tool         string `json:"tool,omitempty"`
	Path         string `json:"path,omitempty"`
	SupersededBy string `json:"superseded_by,omitempty"`
	// Lines are the observed ranges. A choice without them takes no coordinate.
	Lines string `json:"lines,omitempty"`
}

// citationRepairKeyField carries a repair refusal's normalized offender key.
const citationRepairKeyField = "citation_repair_key"

// CloseoutRepairHintData names the rejected occurrences by repair ID and offers
// observed choices. Valid occurrences need no mention: the host retains them.
func CloseoutRepairHintData(roots evidence.CitationRoots, draft CloseoutDraft, resolved DraftCitationResolution, ev CloseoutEvidence, offenders []string) map[string]any {
	data := draftHintData(offenders, ev.Ledger)
	links := linkableURLs(ev.Ledger)
	citationID, linkID, linkURL, sourceNeeded := "", "", "", false
	outcomes := make(map[int]OccurrenceResolution, len(resolved.Occurrences))
	for _, outcome := range resolved.Occurrences {
		outcomes[outcome.OccurrenceIndex] = outcome
	}
	var targets []map[string]any
	var document []string
	var rejected []CoordinatorCitedEvidence
	for _, occurrence := range draft.Occurrences {
		outcome := outcomes[occurrence.Index]
		if !outcome.Rejected() {
			continue
		}
		if occurrence.Citation != nil {
			rejected = append(rejected, citedEvidenceFrom(*occurrence.Citation))
			if _, named := data["citation_file"]; !named && outcome.Outcome == CitationUnverifiable {
				if operand := citedFileOperand(roots, ev.Ledger, *occurrence.Citation); operand != "" {
					data["citation_file"] = operand
				}
			}
		}
		switch {
		case occurrence.RepairID != "":
			target := map[string]any{
				"id": occurrence.RepairID, "token": occurrence.Token,
				"defect": string(outcome.Outcome), "web_link": occurrence.Kind == citationmd.KindWebLink,
			}
			if occurrence.Citation != nil {
				if citationTargetsUnavailableBody(ev.Ledger, *occurrence.Citation) {
					target["defect"] = "body_unavailable"
					target["body_unavailable"] = true
				} else {
					for key, value := range citationRepairOffer(roots, ev.Ledger, *occurrence.Citation) {
						target[key] = value
					}
				}
			}
			if occurrence.Kind == citationmd.KindWebLink {
				if occurrence.Link.Form == citationmd.LinkAutolink {
					target["address"] = occurrence.Link.Destination
				}
				if linkID == "" && len(links) > 0 {
					linkID, linkURL = occurrence.RepairID, links[0]
				}
			} else {
				if citationID == "" {
					citationID = occurrence.RepairID
				}
				_, usable := target["use"]
				_, several := target["candidates"]
				sourceNeeded = sourceNeeded || !usable && !several
			}
			targets = append(targets, target)
		case occurrence.Owner != DraftFieldSynthesis:
			document = append(document, occurrence.Owner+": "+occurrence.Token)
		}
	}
	data["repair_targets"] = targets
	data["citation_directive"], data["link_directive"], data["link_directive_url"] = citationID, linkID, linkURL
	data["source_needed"] = sourceNeeded
	data["refused_repairs"] = []map[string]any{}
	data["repair_observations"] = ""
	data["document_citation_targets"] = document
	data["retained_document"] = ReportDocumentFence(draft)
	if choices := citationRepairObservations(roots, ev.Ledger, rejected); len(choices) > 0 {
		if raw, err := json.Marshal(choices); err == nil {
			data["repair_observations"] = string(raw)
		}
	}
	return data
}

// draftHintData is GroundingHintData for Markdown, where a web citation is a link the
// reader can follow.
func draftHintData(offenders []string, ev evidence.Ledger) map[string]any {
	data := GroundingHintData(offenders, ev)
	report := FormatOffenderReport(linkableURLs(ev))
	data["observed_urls_count"], data["observed_urls_sample"], data["observed_urls_omitted"] = report.Count, report.Sample, report.Omitted
	return data
}

// linkableURLs lists the observed URLs a link can cite. A page on this machine is
// cited by its handle, as is a capture of a project file, which has no address.
func linkableURLs(ev evidence.Ledger) []string {
	return slices.DeleteFunc(evidence.ObservedURLsSorted(ev), func(observed string) bool {
		return namesThisMachine(observed) || strings.HasPrefix(observed, egress.StaticCaptureOrigin)
	})
}

// citedFileOperand is the command word that opens the file a citation names, or
// whose record it names. It is empty unless one attached folder holds the file.
func citedFileOperand(roots evidence.CitationRoots, ev evidence.Ledger, citation citationmd.Citation) string {
	path := citation.Path
	if path == "" {
		if rec, ok := evidence.ResolveHandle(ev, citation.Handle); ok {
			path = rec.PrimaryLedgerPath()
		}
	}
	return fileOperand(roots, ev, path)
}

// fileOperand is the command word that names an existing file of an attached
// folder, or "" when path names none or several.
func fileOperand(roots evidence.CitationRoots, ev evidence.Ledger, path string) string {
	path, candidates := resolveWrittenPath(roots, ev, path)
	if len(candidates) > 0 {
		return ""
	}
	_, display, ok := evidence.ResolveCitationFile(roots, path)
	if !ok {
		return ""
	}
	id := evidence.ResolvePathIdentity(roots, display)
	for _, root := range roots.Roots {
		if root.ID == id.RootID && root.Variable != "" && !root.Outside {
			return toolreach.QuotePath(filepath.Join(root.Path, id.ScopeRel), map[string]string{root.Variable: root.Path})
		}
	}
	return ""
}

// citationTargetsUnavailableBody reports whether a rejected citation targets
// a record whose stored body failed verification and is unavailable.
func citationTargetsUnavailableBody(ev evidence.Ledger, citation citationmd.Citation) bool {
	if h := strings.TrimSpace(citation.Handle); h != "" {
		if _, ok := evidence.ResolveHandle(ev, h); ok && ev.BodyUnavailable(h) {
			return true
		}
	}
	if p := strings.TrimSpace(citation.Path); p != "" {
		hasUnavailable := false
		hasHealthy := false
		for handle, rec := range ev.Handles {
			if rec.PrimaryLedgerPath() != p || rec.IsGate() {
				continue
			}
			if ev.BodyUnavailable(handle) {
				hasUnavailable = true
			} else if rec.SupersededBy == "" {
				hasHealthy = true
			}
		}
		if hasUnavailable && !hasHealthy {
			return true
		}
	}
	return false
}

// citationRepairOffer names a replacement the model can actually send for a refused
// coordinate: the path form with the cited lines the path's numbered records showed,
// and when they showed none of them the bare handle of the newest record that showed
// text of the file. A record that only concerns the file, such as a page served from
// it, is no source for its lines and is never offered for them. A coordinate on a
// worker's record may have no other repair, since nothing lets the coordinator re-read
// for that worker. It names only what settles when it is sent back.
func citationRepairOffer(roots evidence.CitationRoots, ev evidence.Ledger, citation citationmd.Citation) map[string]any {
	if citation.Line <= 0 && citation.Path == "" {
		return nil
	}
	path, candidates := resolveWrittenPath(roots, ev, citation.Path)
	if len(candidates) > 0 {
		spelled := make([]string, 0, len(candidates))
		for _, candidate := range candidates {
			spelled = append(spelled, "`"+citationmd.Citation{Path: candidate, Line: citation.Line, EndLine: citation.EndLine}.Token()+"`")
		}
		return map[string]any{"candidates": strings.Join(spelled, ", ")}
	}
	if citation.Line <= 0 && len(ev.ByPath) > 0 {
		return nil
	}
	cited, known := evidence.ResolveHandle(ev, citation.Handle)
	if path != "" {
		path = evidence.LedgerPathKey(roots, path, ev.ByPath)
	} else if known {
		path = cited.Path
	}
	end := max(citation.EndLine, citation.Line)
	active := currentRecords(ev, path)
	newest := ""
	if i := slices.IndexFunc(active, func(rec evidence.Record) bool { return evidence.ShowsText(rec, path) }); i >= 0 {
		newest = active[i].Handle
	}
	if run, ok := evidence.LongestObservedRun(active, path, citation.Line, end); ok {
		if shown := (citationmd.Citation{Path: path, Line: run.Start, EndLine: run.End}); citationSettles(roots, ev, shown) {
			return map[string]any{"use": shown.Token()}
		}
	}
	namesFile := citation.Path != ""
	if cited := (citationmd.Citation{Path: citation.Path, Line: citation.Line, EndLine: citation.EndLine}); namesFile && citation.Handle != "" && citationSettles(roots, ev, cited) {
		return map[string]any{"use": cited.Token()}
	}
	if newest == "" && !namesFile && known && cited.SupersededBy == "" && !cited.IsGate() && !cited.Survey && !ev.BodyUnavailable(citation.Handle) {
		newest = citation.Handle
	}
	if newest == "" && !namesFile && len(ev.ByPath) == 0 {
		newest = newestCitableHandle(ev)
	}
	if newest == "" || !citationSettles(roots, ev, citationmd.Citation{Handle: newest}) {
		return nil
	}
	return map[string]any{"use": newest, "worker_output": strings.Contains(newest, ":")}
}

// citationSettles reports whether the host accepts a citation it is about to offer.
func citationSettles(roots evidence.CitationRoots, ev evidence.Ledger, citation citationmd.Citation) bool {
	outcome := classifyDraftFinding(roots, WorkerFindingInput{Evidence: citation.Handle, Path: citation.Path, Line: citation.Line, EndLine: citation.EndLine, Excerpt: citation.Excerpt}, ev)
	return outcome.class == closeoutCitationGrounded || outcome.class == closeoutCitationSurvey
}

func newestCitableHandle(ev evidence.Ledger) string {
	handles := evidence.HandlesSorted(ev)
	for i := len(handles) - 1; i >= 0; i-- {
		rec, ok := evidence.ResolveHandle(ev, handles[i])
		if !ok || rec.SupersededBy != "" || rec.IsGate() || rec.Survey || ev.BodyUnavailable(handles[i]) {
			continue
		}
		return handles[i]
	}
	return ""
}

// FindingCitation is a bracket citation for a worker's finding that resolves in the
// union of legs: the coordinate with its excerpt when the record holds that text, the
// coordinate when the record covers the line, and otherwise the path.
func FindingCitation(roots evidence.CitationRoots, ev evidence.Ledger, path string, line int, excerpt string) string {
	path, candidates := resolveWrittenPath(roots, ev, path)
	if path == "" || len(candidates) > 0 {
		return ""
	}
	for _, finding := range []WorkerFindingInput{{Path: path, Line: line, Excerpt: excerpt}, {Path: path, Line: line}, {Path: path}} {
		if (finding.Line <= 0 && line > 0 && finding.Excerpt != "") || (finding.Line > 0 && line <= 0) {
			continue
		}
		if classifyDraftFinding(roots, finding, ev).class == closeoutCitationGrounded {
			return "[" + citationmd.Citation{Path: finding.Path, Line: finding.Line, Excerpt: finding.Excerpt}.Token() + "]"
		}
	}
	return ""
}

// CitationRepairRefusalData reports a refused repair. Offenders name the target for
// the model; the key uses only values and reasons, so a changing ID is no new
// offender.
func CitationRepairRefusalData(defects []RepairDefect) map[string]any {
	offenders := make([]string, 0, len(defects))
	keys := make([]string, 0, len(defects))
	for _, defect := range defects {
		parts := []string{}
		if defect.Target != "" {
			parts = append(parts, defect.Target)
		}
		if defect.Value != "" {
			parts = append(parts, defect.Value)
		}
		parts = append(parts, string(defect.Reason))
		offenders = append(offenders, strings.Join(parts, " "))
		keys = append(keys, defect.Value+"|"+string(defect.Reason))
	}
	data := OffenderHintData(offenders)
	data[citationRepairKeyField] = strings.Join(keys, ",")
	refused := make([]map[string]any, 0, len(defects))
	for _, defect := range defects {
		refused = append(refused, map[string]any{"target": defect.Target, "value": defect.Value, "reason": string(defect.Reason)})
	}
	data["refused_repairs"] = refused
	return data
}

// CitationSyntaxRefusalData reports parse issues by the source they name.
func CitationSyntaxRefusalData(issues []citationmd.Issue) map[string]any {
	offenders := make([]string, 0, len(issues))
	for _, issue := range issues {
		offenders = append(offenders, issue.Token+" "+string(issue.Code))
	}
	return OffenderHintData(offenders)
}

func citationRepairObservations(roots evidence.CitationRoots, ev evidence.Ledger, rejected []CoordinatorCitedEvidence) []citationRepairObservation {
	out := make([]citationRepairObservation, 0, citationRepairSampleCap)
	seen := make(map[string]bool)
	add := func(rec evidence.Record) {
		if len(out) == citationRepairSampleCap || seen[rec.Handle] || rec.IsGate() {
			return
		}
		seen[rec.Handle] = true
		choice := citationRepairObservation{Evidence: rec.Handle, Tool: rec.SourceTool, Path: rec.PrimaryLedgerPath(), SupersededBy: rec.SupersededBy}
		if !rec.Survey && !rec.IsGate() && rec.ShowedLineNumbers() {
			choice.Lines = observedLineRanges(rec)
		}
		out = append(out, choice)
	}
	handles := evidence.HandlesSorted(ev)
	for _, citation := range rejected {
		if rec, known := evidence.ResolveHandle(ev, citation.Evidence); known {
			add(rec)
			if replacement, ok := evidence.ResolveHandle(ev, rec.SupersededBy); ok {
				add(replacement)
			}
		}
		kind, _ := evidence.ParseHandleOrdinal(strings.TrimSpace(citation.Evidence))
		path := evidence.LedgerPathKey(roots, citation.Path, ev.ByPath)
		for i := len(handles) - 1; i >= 0; i-- {
			rec := ev.Handles[handles[i]]
			if rec.SupersededBy != "" {
				continue
			}
			if (kind != "" && (rec.Kind == kind || rec.SourceTool == kind)) || (path != "" && rec.PrimaryLedgerPath() == path) {
				add(rec)
			}
		}
	}
	if len(rejected) > 0 && len(out) == 0 {
		for i := len(handles) - 1; i >= 0; i-- {
			rec := ev.Handles[handles[i]]
			if rec.SupersededBy == "" {
				add(rec)
			}
		}
	}
	return out
}

func observedLineRanges(rec evidence.Record) string {
	ranges := make([]string, 0, len(rec.LineRanges))
	for _, r := range rec.LineRanges {
		ranges = append(ranges, fmt.Sprintf("%d-%d", r.Start, r.End))
	}
	return strings.Join(ranges, ",")
}

const (
	// citationFaultLine bounds the observed text that a refusal repeats.
	citationFaultLine = 200
	// citationFaultReadings bounds the readings named for one place.
	citationFaultReadings = 4
)

// Rejection facts that list the refused citations by what the round observed
// where they point. Each citation stands in one of them, with the result and what
// that result shows in parentheses.
const (
	CitationsUnobserved  = "citations_unobserved"   // no result of the round fits
	CitationsWithoutFile = "citations_without_file" // the named result shows no file; only its handle is listed
	CitationsOtherFile   = "citations_other_file"   // the named result shows another file
	CitationsOtherText   = "citations_other_text"   // the line reads differently
	CitationsOtherLines  = "citations_other_lines"  // other lines of the file were read
	CitationsNoLines     = "citations_no_lines"     // the file is known, and no line of it was read
)

// CitationFaults lists every refused citation under what this round observed at
// the place it names. The worker can then correct all of them at once. The
// observation never changes the report.
func CitationFaults(roots evidence.CitationRoots, findings []WorkerFindingInput, eval WorkerCitationEval, ev evidence.Ledger) map[string][]string {
	faults := map[string][]string{}
	seen := map[string]bool{}
	for i, res := range eval.Resolutions {
		if i >= len(findings) || res.Verdict.Grounded() {
			continue
		}
		offender := FormatResolutionOffender(res, findings[i])
		if seen[offender] || !slices.Contains(eval.Offenders, offender) {
			continue
		}
		seen[offender] = true
		fact, shown := observedAtPlace(roots, findings[i], ev)
		switch {
		case fact == CitationsWithoutFile:
			offender = shown
		case shown != "":
			offender += " (" + shown + ")"
		}
		if !slices.Contains(faults[fact], offender) {
			faults[fact] = append(faults[fact], offender)
		}
	}
	return faults
}

// observedAtPlace is the fact that lists the finding, and what the round's
// readings show where it points.
func observedAtPlace(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) (fact, shown string) {
	path, line := strings.TrimSpace(finding.Path), finding.Line
	if p, n, ok := evidence.SplitPathLineToken(path); ok {
		path, line = p, cmp.Or(line, n)
	}
	key := evidence.LedgerPathKey(roots, path, ev.ByPath)
	if path == "" || key == "" {
		rec, known := evidence.ResolveHandle(ev, finding.Evidence)
		switch {
		case !known:
			return CitationsUnobserved, ""
		case rec.PrimaryLedgerPath() == "":
			return CitationsWithoutFile, rec.Handle
		default:
			return CitationsOtherFile, rec.Handle + ": " + rec.PrimaryLedgerPath()
		}
	}
	var readings []string
	for _, handle := range slices.Backward(ev.ByPath[key]) {
		rec, ok := evidence.ResolveHandle(ev, handle)
		if !ok || rec.Survey || rec.SupersededBy != "" {
			continue
		}
		if text, found := rec.LineAt(key, line); found && line > 0 {
			return CitationsOtherText, fmt.Sprintf("%s: %q", rec.Handle, shortLine(text))
		}
		if ranges := observedLineRanges(rec); ranges != "" && len(readings) < citationFaultReadings {
			readings = append(readings, rec.Handle+": "+ranges)
		}
	}
	if len(readings) == 0 {
		return CitationsNoLines, ""
	}
	return CitationsOtherLines, strings.Join(readings, ", ")
}

func shortLine(text string) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) > citationFaultLine {
		return string(runes[:citationFaultLine]) + "…"
	}
	return string(runes)
}
