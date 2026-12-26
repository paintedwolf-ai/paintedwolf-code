package guidance

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/indexwatch"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// ToolResultFacts records an invocation outcome and feedback.
type ToolResultFacts struct {
	// WorkflowAdvanced is the handler-stated advancement for this invocation.
	WorkflowAdvanced *bool
	// ContentReplaced prevents parallel captures from exposing content policy replaced or withheld.
	ContentReplaced bool
	// ProviderErrorCode is a structured error identifier supplied by a provider adapter.
	ProviderErrorCode string
	// The zero outcome resolves as completed.
	Outcome api.ToolResultOutcome
	// Codes retain feedback order, with a settled refusal first for card selection.
	Codes []policycode.Code
	// Feedback retains distinct observations; Codes is its unique code projection.
	Feedback []api.ToolFeedback
	// Rendered lists raised codes whose copy the output already carries.
	Rendered []policycode.Code
	// Confine is the post-invoke boundary observation.
	Confine           confine.Observation
	CommandExitedZero bool
	// PythonUnresolvedPlaces records the finished run’s output and published paths for post-invoke guidance.
	PythonUnresolvedPlaces []PythonReferencePlaces
	// PythonOutsidePaths records post-activation outside-path denials observed
	// across one or more Portable Python executions within this tool call.
	PythonOutsidePaths *PythonOutsidePaths
	// IndexWatch is the Git index a command started with; post-invoke guidance
	// releases it.
	IndexWatch indexwatch.Snapshot
	// RecordOutcomeNotices holds committed row outcomes whose relation declares
	// a caller-facing notice in its YAML specification.
	RecordOutcomeNotices []RecordOutcomeNotice
	// RecordOutcomeNoticesUnknown is set when the call wrote records whose
	// committed outcomes could not be read (query failure or unreadable row).
	RecordOutcomeNoticesUnknown bool
	// RecordOutcomeUnknownRelations lists any relation names known for an
	// unreadable outcome record.
	RecordOutcomeUnknownRelations []string
}

// RecordOutcomeNotice identifies one committed row outcome to surface in tool
// result feedback.
type RecordOutcomeNotice struct {
	Relation string `json:"relation"`
	RowID    string `json:"row"`
	Outcome  string `json:"outcome"`
}

// WithRecordOutcomeNotices appends unique record outcome notices in order.
func (f ToolResultFacts) WithRecordOutcomeNotices(notices ...RecordOutcomeNotice) ToolResultFacts {
	if len(notices) == 0 {
		return f
	}
	out := slices.Clone(f.RecordOutcomeNotices)
	for _, notice := range notices {
		if !slices.Contains(out, notice) {
			out = append(out, notice)
		}
	}
	f.RecordOutcomeNotices = out
	return f
}

// WithRecordOutcomeNoticesUnknown marks that committed row outcomes could not
// be read for this call, recording any known relation names.
func (f ToolResultFacts) WithRecordOutcomeNoticesUnknown(relations ...string) ToolResultFacts {
	f.RecordOutcomeNoticesUnknown = true
	out := slices.Clone(f.RecordOutcomeUnknownRelations)
	for _, rel := range relations {
		if rel != "" && !slices.Contains(out, rel) {
			out = append(out, rel)
		}
	}
	f.RecordOutcomeUnknownRelations = out
	return f
}

// RenderRecordOutcomeNotices renders each declared outcome notice from its
// relation's YAML outcome_notices specification.
func RenderRecordOutcomeNotices(notices []RecordOutcomeNotice) []string {
	var lines []string
	for _, n := range notices {
		rel, ok := recordrelations.Lookup(n.Relation)
		if !ok || rel.Write == nil {
			continue
		}
		text := strings.TrimSpace(rel.Write.OutcomeNotice(n.Outcome))
		if text == "" {
			continue
		}
		if n.RowID != "" {
			lines = append(lines, fmt.Sprintf("%s %s: %s", n.Relation, n.RowID, text))
		} else {
			lines = append(lines, fmt.Sprintf("%s: %s", n.Relation, text))
		}
	}
	return lines
}

// RenderRecordOutcomeUnknown renders the YAML-defined fallback notice when
// committed row outcomes could not be read after a write.
func RenderRecordOutcomeUnknown(unknown bool, relations []string) string {
	if !unknown {
		return ""
	}
	text := strings.TrimSpace(recordrelations.OutcomeNoticesUnknown)
	if text == "" {
		return ""
	}
	if len(relations) > 0 {
		return fmt.Sprintf("%s: %s", strings.Join(relations, ", "), text)
	}
	return text
}

// PythonReferencePlaces identifies one portable execution so repeated facts
// from the invocation and its settlement contribute its counts just once.
type PythonReferencePlaces struct {
	// StreamReferences holds value-free references emitted into a command stage until its output settles.
	StreamReferences map[string]struct{} `json:"-"`
	ExecutionID      string
	Places           []pythonruntime.ReferencePlace
}

// WithPythonReferencePlaces combines observations from individual command stages.
func (f ToolResultFacts) WithPythonReferencePlaces(observations ...PythonReferencePlaces) ToolResultFacts {
	for _, observation := range observations {
		if !slices.ContainsFunc(f.PythonUnresolvedPlaces, func(old PythonReferencePlaces) bool { return old.ExecutionID == observation.ExecutionID }) {
			f.PythonUnresolvedPlaces = append(slices.Clone(f.PythonUnresolvedPlaces), observation)
		}
	}
	return f
}

// PythonOutsidePaths carries aggregated post-activation outside-path denials
// for a single tool invocation along with the invocation's usable folder
// variables (active folder first).
type PythonOutsidePaths struct {
	Summary    *pythonruntime.OutsidePathSummary
	FolderVars []string
}

// Empty reports whether no outside-path denials were recorded.
func (p *PythonOutsidePaths) Empty() bool {
	return p == nil || p.Summary.Empty()
}

// WithPythonOutsidePaths merges post-activation outside-path denials in
// execution order, preserving the saturating counter, first-seen sample cap,
// and usable folder variable list.
func (f ToolResultFacts) WithPythonOutsidePaths(obs *PythonOutsidePaths) ToolResultFacts {
	if obs.Empty() {
		return f
	}
	var mergedSummary *pythonruntime.OutsidePathSummary
	var folderVars []string
	if f.PythonOutsidePaths != nil {
		mergedSummary = pythonruntime.MergeOutsidePathSummaries(f.PythonOutsidePaths.Summary, obs.Summary)
		folderVars = slices.Clone(f.PythonOutsidePaths.FolderVars)
	} else {
		mergedSummary = obs.Summary.Clone()
	}
	if len(folderVars) == 0 && len(obs.FolderVars) > 0 {
		folderVars = slices.Clone(obs.FolderVars)
	}
	f.PythonOutsidePaths = &PythonOutsidePaths{
		Summary:    mergedSummary,
		FolderVars: folderVars,
	}
	return f
}

// Resolution returns completed for an unstated outcome.
func (f ToolResultFacts) Resolution() api.ToolResultOutcome {
	if f.Outcome == "" {
		return api.ToolResultOutcomeCompleted
	}
	return f.Outcome
}

// Succeeded reports whether this invocation resolved as a usable result.
func (f ToolResultFacts) Succeeded() bool {
	return f.Resolution() == api.ToolResultOutcomeCompleted
}

// UnstatedNonSuccess reports a non-success outcome with no stated Code.
func (f ToolResultFacts) UnstatedNonSuccess() bool {
	return f.Resolution().IsUnsuccessful() && f.PrimaryCode().IsZero()
}

// PrimaryCode drives card selection.
func (f ToolResultFacts) PrimaryCode() policycode.Code {
	if len(f.Codes) == 0 {
		return policycode.Code{}
	}
	return f.Codes[0]
}

// HasCode reports whether code was already raised against this result.
func (f ToolResultFacts) HasCode(code policycode.Code) bool {

	if code.IsZero() {
		return false
	}
	for _, existing := range f.Codes {
		if existing == code {
			return true
		}
	}
	return false
}

// CodeOf returns the raised code whose identifier is id; feedback carries the
// identifier, Codes the declared value.
func (f ToolResultFacts) CodeOf(id string) (policycode.Code, bool) {
	for _, code := range f.Codes {
		if code.String() == id {
			return code, true
		}
	}
	return policycode.Code{}, false
}

// WithCode adds a code once.
func (f ToolResultFacts) WithCode(code policycode.Code) ToolResultFacts {
	if f.HasCode(code) {
		return f
	}
	return f.WithFeedback(code, nil, nil)
}

// RenderedCode reports whether the output already carries code's copy.
func (f ToolResultFacts) RenderedCode(code policycode.Code) bool {
	return !code.IsZero() && slices.Contains(f.Rendered, code)
}

// WithRendered raises code and records that its copy is in the output.
func (f ToolResultFacts) WithRendered(code policycode.Code) ToolResultFacts {
	next := f.WithCode(code)
	if code.IsZero() || next.RenderedCode(code) {
		return next
	}
	next.Rendered = append(slices.Clone(next.Rendered), code)
	return next
}

// WithFeedback raises one code with its details and subject.
func (f ToolResultFacts) WithFeedback(code policycode.Code, details map[string]any, subject *api.FeedbackSubject) ToolResultFacts {

	if code.IsZero() {
		return f
	}
	if len(details) == 0 {
		details = nil
	}
	for _, item := range f.Feedback {
		if item.Code == code.String() && reflect.DeepEqual(item.Subject, subject) && reflect.DeepEqual(item.Details, details) {
			return f
		}
	}
	next := f
	if !f.HasCode(code) {
		next.Codes = append(append(make([]policycode.Code, 0, len(f.Codes)+1), f.Codes...), code)
	}
	next.Feedback = append(append(make([]api.ToolFeedback, 0, len(f.Feedback)+1), f.Feedback...), api.ToolFeedback{
		Code: code.String(), Details: cloneDetails(details), Subject: cloneFeedbackSubject(subject),
	})
	return next
}

// WithOutcome retains the most decisive outcome.
func (f ToolResultFacts) WithOutcome(outcome api.ToolResultOutcome) ToolResultFacts {
	if outcomeRank(outcome) <= outcomeRank(f.Outcome) {
		return f
	}
	next := f
	next.Outcome = outcome
	return next
}

// Merge combines outcome and feedback.
func (f ToolResultFacts) Merge(other ToolResultFacts) ToolResultFacts {
	next := f.WithOutcome(other.Outcome)
	next.ContentReplaced = f.ContentReplaced || other.ContentReplaced
	if other.WorkflowAdvanced != nil {
		advanced := *other.WorkflowAdvanced
		next.WorkflowAdvanced = &advanced
	}
	if other.ProviderErrorCode != "" {
		next.ProviderErrorCode = other.ProviderErrorCode
	}
	for _, feedback := range feedbackForFacts(other) {
		if code, ok := other.CodeOf(feedback.Code); ok {
			next = next.WithFeedback(code, feedback.Details, feedback.Subject)
		}
	}
	for _, code := range other.Rendered {
		next = next.WithRendered(code)
	}
	next = next.WithPythonReferencePlaces(other.PythonUnresolvedPlaces...)
	next = next.WithPythonOutsidePaths(other.PythonOutsidePaths)
	next = next.WithRecordOutcomeNotices(other.RecordOutcomeNotices...)
	if other.RecordOutcomeNoticesUnknown {
		next = next.WithRecordOutcomeNoticesUnknown(other.RecordOutcomeUnknownRelations...)
	}
	next.Confine = f.Confine.Merge(other.Confine)
	next.CommandExitedZero = f.CommandExitedZero || other.CommandExitedZero
	if other.IndexWatch.Active() {
		next.IndexWatch = other.IndexWatch
	}
	return next
}

// Then returns the facts after a later stage that may replace the content.
// A replacing stage supersedes every fact stated about the replaced body, so
// only its own facts survive; otherwise the stages merge.
func (f ToolResultFacts) Then(next ToolResultFacts) ToolResultFacts {
	if next.ContentReplaced {
		return next
	}
	return f.Merge(next)
}

// FeedbackFor returns the observation for code.
func (f ToolResultFacts) FeedbackFor(code policycode.Code) api.ToolFeedback {
	for _, item := range f.Feedback {
		if item.Code == code.String() {
			return item
		}
	}
	return api.ToolFeedback{Code: code.String()}
}

func cloneDetails(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	return jsonvalue.CloneMap(in)
}

func cloneFeedbackSubject(in *api.FeedbackSubject) *api.FeedbackSubject {
	if in == nil {
		return nil
	}
	copy := *in
	return &copy
}

// outcomeRank orders outcomes by how decisively they end an invocation.
func outcomeRank(outcome api.ToolResultOutcome) int {
	switch outcome {
	case api.ToolResultOutcomeRejected:
		return 3
	case api.ToolResultOutcomeError:
		return 2
	case api.ToolResultOutcomeCompleted:
		return 1
	default:
		return 0
	}
}
