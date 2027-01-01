package guidance

import (
	"reflect"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/indexwatch"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/osrefusal"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/rowsecrets"
	"github.com/lycaon/lycaon/pkg/api"
)

// RedactionReceipt comes from the outbound screen for this invocation.
type RedactionReceipt struct {
	Token string
	Count int
}

// ToolResultFacts records an invocation outcome and feedback.
type ToolResultFacts struct {
	Redaction *RedactionReceipt
	QueryYear string
	// HostNote includes the separator for the message. It never enters evidence.
	HostNote string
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
	// SystemRefusal is the first operating system refusal across native stages.
	SystemRefusal *osrefusal.Refusal
	// LeftOut are the first files that a path rule kept a walk from reading.
	LeftOut []LeftOutPath
	// LeftOutMore reports files left out beyond those LeftOut names.
	LeftOutMore bool
	// Confine is the post-invoke boundary observation.
	Confine           confine.Observation
	CommandExitedZero bool
	// PythonUnresolvedPlaces records the finished run’s output and published paths for post-invoke guidance.
	PythonUnresolvedPlaces []PythonReferencePlaces
	// PythonOutsidePaths records post-activation outside-path denials observed
	// across one or more Portable Python executions within this tool call.
	PythonOutsidePaths *PythonOutsidePaths
	// LostVersion is the first version file that this call asked for and
	// that is not kept. The program itself sees a missing file.
	LostVersion *LostVersion
	// IndexWatch is the Git index a command started with; post-invoke guidance
	// releases it.
	IndexWatch indexwatch.Snapshot
	// RecordOutcomeNotices are record outcomes that the relation's catalog entry
	// has a notice for.
	RecordOutcomeNotices []RecordOutcomeNotice
	// RecordOutcomesUnknown is set when records were written and their outcomes
	// could not be read. RecordOutcomeUnknownRelations names the relations known.
	RecordOutcomesUnknown         bool
	RecordOutcomeUnknownRelations []recordrelations.Name
	// RowWrites are the writes in record relations that this call settled.
	RowWrites []RowWrites
	// RowSecrets are the columns of rows that this call wrote in which the host
	// replaced a secret value.
	RowSecrets rowsecrets.Found
}

// WithRowSecrets adds the columns in which the host replaced a secret value.
func (f ToolResultFacts) WithRowSecrets(found rowsecrets.Found) ToolResultFacts {
	f.RowSecrets = f.RowSecrets.With(found)
	return f
}

// RowWrites is what one write did in one relation. A repeated fact has the same
// Write and counts once.
type RowWrites struct {
	Relation      recordrelations.Name
	Write         string
	Changed, Same int
	// Unmatched is the form of a statement that succeeded and wrote no row.
	Unmatched recordrelations.WriteFormKind
}

// WithRowWrites adds what writes did in record relations.
func (f ToolResultFacts) WithRowWrites(writes ...RowWrites) ToolResultFacts {
	out := slices.Clone(f.RowWrites)
	for _, w := range writes {
		if !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	f.RowWrites = out
	return f
}

// RenderRowWrites says for each relation what the writes did there, and for each
// form of statement that wrote no row that it did not.
func RenderRowWrites(writes []RowWrites) []string {
	var lines []string
	add := func(line string) {
		if line != "" && !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	for _, w := range writes {
		changed, same := 0, 0
		for _, other := range writes {
			if other.Relation == w.Relation {
				changed, same = changed+other.Changed, same+other.Same
			}
		}
		add(recordrelations.RowsChanged(w.Relation, changed, same))
	}
	for _, w := range writes {
		if rel, ok := recordrelations.Lookup(string(w.Relation)); ok && w.Unmatched != "" {
			add(recordrelations.Unmatched(rel, w.Unmatched))
		}
	}
	return lines
}

// RecordOutcomeNotice names the outcome that one record of a relation had, and
// the row of somebody else that caused it when that is another one.
type RecordOutcomeNotice struct {
	Relation recordrelations.Name
	RowID    string
	Outcome  string
	Other    string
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

// WithRecordOutcomesUnknown marks that the outcomes of written records could not
// be read.
func (f ToolResultFacts) WithRecordOutcomesUnknown(relations ...recordrelations.Name) ToolResultFacts {
	f.RecordOutcomesUnknown = true
	out := slices.Clone(f.RecordOutcomeUnknownRelations)
	for _, rel := range relations {
		if rel != "" && !slices.Contains(out, rel) {
			out = append(out, rel)
		}
	}
	f.RecordOutcomeUnknownRelations = out
	return f
}

// RenderRecordOutcomeNotices writes each notice in its relation's own words.
func RenderRecordOutcomeNotices(notices []RecordOutcomeNotice) []string {
	var lines []string
	for _, n := range notices {
		rel, ok := recordrelations.Lookup(string(n.Relation))
		if !ok {
			continue
		}
		if text := rel.Write.OutcomeNotice(n.Outcome, n.Other); text != "" {
			row := strings.TrimSuffix(string(n.Relation)+" "+n.RowID, " ")
			lines = append(lines, row+": "+text)
		}
	}
	return lines
}

// shownNames bounds the names one sentence lists.
const shownNames = 20

// ShownNames returns the names a sentence lists and how many it leaves out.
func ShownNames(names []string) (shown []string, more int) {
	shown = names[:min(len(names), shownNames)]
	return shown, len(names) - len(shown)
}

// RenderRecordOutcomeUnknown writes the catalog's notice for records whose
// outcomes could not be read.
func RenderRecordOutcomeUnknown(facts ToolResultFacts) string {
	if !facts.RecordOutcomesUnknown {
		return ""
	}
	if len(facts.RecordOutcomeUnknownRelations) == 0 {
		return recordrelations.OutcomeNoticesUnknown
	}
	names := make([]string, len(facts.RecordOutcomeUnknownRelations))
	for i, name := range facts.RecordOutcomeUnknownRelations {
		names[i] = string(name)
	}
	return strings.Join(names, ", ") + ": " + recordrelations.OutcomeNoticesUnknown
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

// LostVersion names a version of a source file whose bytes are not kept.
type LostVersion struct {
	Path        string
	VersionPath string
}

// WithLostVersion keeps the first one of the call.
func (f ToolResultFacts) WithLostVersion(lost *LostVersion) ToolResultFacts {
	if f.LostVersion == nil {
		f.LostVersion = lost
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

// WithSystemRefusal keeps a bounded observation even if a walk fails at every entry.
func (f ToolResultFacts) WithSystemRefusal(ref *osrefusal.Refusal) ToolResultFacts {
	if f.SystemRefusal == nil {
		f.SystemRefusal = ref
	}
	return f
}

// maxLeftOutPaths bounds the files a result names.
const maxLeftOutPaths = 20

// LeftOutPath is a file that a built-in command did not read because of a path rule.
type LeftOutPath struct {
	Path string
	// Rule is the pattern as the person wrote it.
	Rule string
	// Asks reports that the person can approve the file.
	Asks bool
}

// WithLeftOut adds files that a path rule kept closed.
func (f ToolResultFacts) WithLeftOut(paths ...LeftOutPath) ToolResultFacts {
	for _, path := range paths {
		switch {
		case slices.Contains(f.LeftOut, path):
		case len(f.LeftOut) == maxLeftOutPaths:
			f.LeftOutMore = true
		default:
			f.LeftOut = append(slices.Clip(f.LeftOut), path)
		}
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
	next.HostNote += other.HostNote
	if other.Redaction != nil {
		next.Redaction = other.Redaction
	}
	if other.QueryYear != "" {
		next.QueryYear = other.QueryYear
	}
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
	next = next.WithLostVersion(other.LostVersion)
	next = next.WithSystemRefusal(other.SystemRefusal)
	next = next.WithLeftOut(other.LeftOut...)
	next.LeftOutMore = next.LeftOutMore || other.LeftOutMore
	next = next.WithRowSecrets(other.RowSecrets)
	next = next.WithRowWrites(other.RowWrites...)
	next = next.WithRecordOutcomeNotices(other.RecordOutcomeNotices...)
	if other.RecordOutcomesUnknown {
		next = next.WithRecordOutcomesUnknown(other.RecordOutcomeUnknownRelations...)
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

// FeedbackAll returns every observation recorded for code in raise order.
func (f ToolResultFacts) FeedbackAll(code policycode.Code) []api.ToolFeedback {
	var out []api.ToolFeedback
	for _, item := range f.Feedback {
		if item.Code == code.String() {
			out = append(out, item)
		}
	}
	return out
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
