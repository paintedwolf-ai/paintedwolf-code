package guidance

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// bareJSONOffender names a withheld JSON-only response in place of a node.
const bareJSONOffender = "the whole response is JSON"

// MidTurnNoteChargesFriction reports whether withholding for code spends the
// shared grounding budget: a reference that names something unobserved.
// Uncited text is ordinary narration on a tool step, and a malformed node or an
// artifact error makes no claim about evidence.
func MidTurnNoteChargesFriction(code string) bool {
	return hintregistry.InFamily(code, hintregistry.FamilyGroundingFriction)
}

// MidTurnObservation names the OAR observation that selects a code's rule.
func MidTurnObservation(code string) string { return strings.ToLower(code) }

// MidTurnOutcome is the publication decision for one response's text.
type MidTurnOutcome string

const (
	// MidTurnSilent means the text holds nothing to say: no note and no debt.
	MidTurnSilent   MidTurnOutcome = "silent"
	MidTurnPublish  MidTurnOutcome = "publish"
	MidTurnWithhold MidTurnOutcome = "withhold"
)

// MidTurnNoteInput is one completed response's screened text and a snapshot of
// the evidence observed before its tool batch runs.
type MidTurnNoteInput struct {
	Text              string
	Roots             evidence.CitationRoots
	SurfaceID         string
	Evidence          CloseoutEvidence
	Presentable       []string
	CitationsRequired bool
	RecentHandles     []string
}

// MidTurnNoteAudit is the decision. Content and Grounding are set to publish;
// Code and Data are set to withhold.
type MidTurnNoteAudit struct {
	Outcome     MidTurnOutcome
	Content     string
	Grounding   *api.CitationGrounding
	ArtifactIDs []string
	Code        string
	Data        map[string]any
	Offenders   []string
	// Attempted reports that the text supplied a citation, valid or not.
	Attempted bool
	// CitationsRequired echoes the requirement this audit applied.
	CitationsRequired bool
	// UncitedTold reports that the model was already told about uncited text and
	// has published nothing since.
	UncitedTold bool
	// RepairMoot reports directives whose kept answer the calls beside them retired.
	RepairMoot bool
	// EvidenceUnreadable reports that the host could not check the text.
	EvidenceUnreadable bool
}

// AuditMidTurnNote validates every supplied reference. Text that supplies none is
// withheld where citations are required; the host attaches references only to a
// final answer. Neither step reads the prose.
func AuditMidTurnNote(in MidTurnNoteInput) MidTurnNoteAudit {
	draft := ParseCloseoutDraft(in.Text, DraftParseOptions(in.Roots, in.Evidence.Ledger))
	audit := MidTurnNoteAudit{Attempted: midTurnCitationCount(draft.Parsed) > 0 || len(draft.Issues) > 0, CitationsRequired: in.CitationsRequired}
	if IsBareJSONResponse(in.Text) {
		return audit.withhold(policycode.MidTurnNoteInvalidSyntax.String(), OffenderHintData([]string{bareJSONOffender}))
	}
	if offenders := midTurnSyntaxOffenders(draft); len(offenders) > 0 {
		return audit.withhold(policycode.MidTurnNoteInvalidSyntax.String(), OffenderHintData(offenders))
	}
	if embeds := CloseoutMarkdownArtifactEmbedIDs(draft.Parsed); len(embeds) > 0 {
		return audit.withhold(policycode.MidTurnNoteMarkdownEmbed.String(), OffenderHintData(embeds))
	}
	if sources := CloseoutUnobservedImageSources(draft.Parsed, in.Evidence.URLSeen); len(sources) > 0 {
		return audit.withhold(policycode.MidTurnNoteImageUnobserved.String(), OffenderHintData(sources))
	}
	judge := CloseoutJudge{Roots: in.Roots, SurfaceID: in.SurfaceID, Evidence: in.Evidence, Presentable: in.Presentable}
	draft = judge.narrow(draft, DraftParseOptions(in.Roots, in.Evidence.Ledger))
	resolved := ResolveDraftCitations(in.Roots, in.SurfaceID, draft, in.Evidence, in.Presentable)
	var unknownArtifacts, unresolved []string
	for _, rejected := range resolved.Rejected() {
		if rejected.Kind == citationmd.KindArtifact {
			unknownArtifacts = append(unknownArtifacts, rejected.Offender)
			continue
		}
		unresolved = append(unresolved, rejected.Offender)
	}
	if len(unknownArtifacts) > 0 {
		data := OffenderHintData(unknownArtifacts)
		data["surface_presentable_ids"] = append([]string(nil), in.Presentable...)
		return audit.withhold(policycode.MidTurnNoteArtifactUnknown.String(), data)
	}
	if len(unresolved) > 0 {
		if len(draft.CitedEvidence) == 0 && !CloseoutLedgerHasCitableEvidence(in.Evidence) {
			return audit.withhold(policycode.MidTurnNoteUrlOnlyUnground.String(), OffenderHintData(unresolved))
		}
		out := audit.withhold(policycode.MidTurnNoteHandleUnground.String(), midTurnHandleData(draftHintData(unresolved, in.Evidence.Ledger), in.RecentHandles))
		out.Offenders = append([]string(nil), unresolved...)
		return out
	}
	cited := midTurnCitationCount(draft.Parsed) > 0
	if !cited && in.CitationsRequired {
		return audit.withhold(policycode.MidTurnNoteUngrounded.String(), midTurnHandleData(map[string]any{}, in.RecentHandles))
	}
	content := strings.TrimSpace(PresentCloseoutMarkdown(draft, resolved))
	if content == "" && len(draft.ArtifactIDs) == 0 {
		audit.Outcome = MidTurnSilent
		return audit
	}
	audit.Outcome, audit.Content, audit.ArtifactIDs = MidTurnPublish, content, draft.ArtifactIDs
	if cited {
		audit.Grounding = BuildCloseoutCitationGrounding(in.Roots, in.SurfaceID, CoordinatorCompletionReport{
			Synthesis: content, CitedEvidence: draft.CitedEvidence, CitedURLs: draft.CitedURLs,
		}, in.Evidence, CloseoutGroundingEval{})
		return audit
	}
	audit.Grounding = EvidenceOptionalGrounding(CoordinatorCompletionReport{})
	return audit
}

func (a MidTurnNoteAudit) withhold(code string, data map[string]any) MidTurnNoteAudit {
	a.Outcome, a.Code, a.Data = MidTurnWithhold, code, data
	return a
}

// midTurnHandleData leads the handle sample with this request's observations,
// which are the ones an update most likely reports.
func midTurnHandleData(data map[string]any, recent []string) map[string]any {
	if len(recent) > 0 {
		data["observed_handles_sample"] = strings.Join(recent, ", ")
	}
	return data
}

func midTurnCitationCount(doc citationmd.Document) int {
	count := 0
	for _, occurrence := range doc.Occurrences {
		switch occurrence.Kind {
		case citationmd.KindCitation, citationmd.KindWorkspaceLink, citationmd.KindWebLink:
			count++
		case citationmd.KindArtifact, citationmd.KindRepair, citationmd.KindReaderAddress:
		}
	}
	return count
}

// midTurnSyntaxOffenders lists damaged nodes, and repair directives, which mean
// something only inside a retained closeout's repair.
func midTurnSyntaxOffenders(draft CloseoutDraft) []string {
	var offenders []string
	for _, issue := range draft.Issues {
		offenders = append(offenders, issue.Token)
	}
	for _, occurrence := range draft.Occurrences {
		if occurrence.Kind == citationmd.KindRepair {
			offenders = append(offenders, occurrence.Token)
		}
	}
	return offenders
}

// SplitRepairDirectives separates the readable `[cite: c1 => …]` directives in text
// from its other words. A line that holds nothing else leaves none.
func SplitRepairDirectives(text string) (words string, directives []string) {
	const taken = "\x00"
	var rest strings.Builder
	at := 0
	for _, occurrence := range citationmd.Parse(text, midTurnStructuralOptions()).Occurrences {
		if occurrence.Kind != citationmd.KindRepair {
			continue
		}
		directives = append(directives, occurrence.Token)
		rest.WriteString(text[at:occurrence.Node.Start] + taken)
		at = occurrence.Node.End
	}
	if len(directives) == 0 {
		return text, nil
	}
	rest.WriteString(text[at:])
	var kept []string
	for line := range strings.Lines(rest.String()) {
		left := strings.ReplaceAll(line, taken, "")
		if left == line || strings.ContainsFunc(left, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			kept = append(kept, left)
		}
	}
	return strings.TrimSpace(strings.Join(kept, "")), directives
}

// midTurnStructuralOptions parse text with no ledger at hand: registered handle
// kinds are attempts, as in the audit, and bare paths stay prose.
func midTurnStructuralOptions() citationmd.Options {
	return citationmd.Options{KnownHandleKind: KnownEvidenceKind(evidence.Ledger{}), KindNamesNoFile: kindNamesNoFile, ReaderAddress: namesThisMachine}
}

// MidTurnTextHasSpeech reports whether text says anything once markers and
// protocol nodes are gone. Marker-only and citation-only text creates no debt.
func MidTurnTextHasSpeech(text string) bool {
	return strings.TrimSpace(citationmd.Project(citationmd.Parse(text, midTurnStructuralOptions()))) != ""
}

// MidTurnTextAttemptsCitation reports a reference or damaged node in text.
func MidTurnTextAttemptsCitation(text string) bool {
	doc := citationmd.Parse(text, midTurnStructuralOptions())
	return midTurnCitationCount(doc) > 0 || len(doc.Issues) > 0
}

// IntentWindowHasCitableObservations reports whether a tool row since the current
// user intent printed a handle the model can cite. Every command prints one.
func IntentWindowHasCitableObservations(history []api.Message) bool {
	for _, msg := range intentWindow(history) {
		if msg.Role == api.MessageRoleTool && len(msg.EvidenceHandles) > 0 {
			return true
		}
	}
	return false
}

// UncitedTextTold reports that the model already knows, in this intent, that
// uncited text stays hidden. A published update of its own ends that.
func UncitedTextTold(history []api.Message) bool {
	for _, msg := range slices.Backward(intentWindow(history)) {
		if api.PolicyFeedbackTells(msg, policycode.MidTurnNoteUngrounded.String()) {
			return true
		}
		if api.IsAgentNoteMessage(msg) && msg.Origin != api.MessageOriginHost {
			return false
		}
	}
	return false
}

// IntentWindowHandles lists this intent's newest handles first, bounded.
func IntentWindowHandles(history []api.Message, limit int) []string {
	window := intentWindow(history)
	var handles []string
	for i := len(window) - 1; i >= 0 && len(handles) < limit; i-- {
		for j := len(window[i].EvidenceHandles) - 1; j >= 0 && len(handles) < limit; j-- {
			handles = append(handles, window[i].EvidenceHandles[j])
		}
	}
	return handles
}

func intentWindow(history []api.Message) []api.Message {
	return history[api.UserIntentBoundary(history):]
}

// MidTurnEvidence unions the session, worker-leg, and current watch-match
// evidence for a mid-turn note audit. An error is not an empty ledger: nothing
// can be decided about citations.
func MidTurnEvidence(ctx context.Context, reader CloseoutEvidenceReader, sessionID string, history []api.Message) (CloseoutEvidence, error) {
	if reader == nil {
		return CloseoutEvidence{}, errors.New("evidence ledger not configured")
	}
	return UnionCloseoutEvidence(ctx, reader, sessionID, history)
}

// WorkersWithoutResult reports whether this intent started a worker that has not
// reported back.
func WorkersWithoutResult(history []api.Message) bool {
	return slices.ContainsFunc(IntentWindowWorkerFacts(history), func(w MidTurnWorkerFact) bool { return w.Status == midTurnWorkerStarted })
}

// MidTurnWorkerFact is one worker's state as dispatch and result rows record it.
type MidTurnWorkerFact struct {
	AgentType string `json:"agent_type"`
	Status    string `json:"status"`
}

// Worker states the host reports. A summary row's own status replaces started.
const midTurnWorkerStarted = "started"

// IntentWindowWorkerFacts lists this intent's workers from structured rows, in
// dispatch order. No text from a worker or the model enters it.
func IntentWindowWorkerFacts(history []api.Message) []MidTurnWorkerFact {
	var facts []MidTurnWorkerFact
	byWorker := map[string]int{}
	for _, msg := range intentWindow(history) {
		for _, dispatch := range msg.ToolResult.StartedWorkers() {
			if _, known := byWorker[dispatch.WorkerID]; known {
				continue
			}
			byWorker[dispatch.WorkerID] = len(facts)
			facts = append(facts, MidTurnWorkerFact{AgentType: dispatch.AgentType, Status: midTurnWorkerStarted})
		}
		if summary := msg.WorkerSummary; summary != nil {
			if i, ok := byWorker[summary.WorkerID]; ok {
				facts[i].Status = string(summary.Status)
				continue
			}
			byWorker[summary.WorkerID] = len(facts)
			facts = append(facts, MidTurnWorkerFact{AgentType: summary.AgentType, Status: string(summary.Status)})
		}
	}
	return facts
}
