package guidance

import (
	"reflect"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/indexwatch"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/pythonruntime"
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
	Codes []string
	// Feedback retains distinct observations; Codes is its unique code projection.
	Feedback []api.ToolFeedback
	// Rendered lists raised codes whose copy the output already carries.
	Rendered []string
	// Confine is the post-invoke boundary observation.
	Confine           confine.Observation
	CommandExitedZero bool
	// PythonUnresolvedPlaces records the finished run’s output and published paths for post-invoke guidance.
	PythonUnresolvedPlaces []PythonReferencePlaces
	// IndexWatch is the Git index a command started with; post-invoke guidance
	// releases it.
	IndexWatch indexwatch.Snapshot
	// SourceNav carries typed source read/write/area observations by invocation identity.
	SourceNav SourceNavObservation
	// ReplacedFeedback records trusted host delivery identities whose raw raised
	// feedback entry was superseded by screened/bounded post-tool advisory delivery.
	ReplacedFeedback []FeedbackReplacement `json:"-"`
}

// FeedbackReplacement identifies one raised feedback occurrence (code + original
// subject) replaced by post-tool advisory delivery.
type FeedbackReplacement struct {
	Code    string
	Subject *api.FeedbackSubject
}

// WithReplacedFeedback records that a post-tool delivery superseded the raw
// raised feedback entry matching (code, subject).
func (f ToolResultFacts) WithReplacedFeedback(code string, subject *api.FeedbackSubject) ToolResultFacts {
	code = strings.TrimSpace(code)
	if code == "" {
		return f
	}
	next := f
	next.ReplacedFeedback = append(slices.Clone(f.ReplacedFeedback), FeedbackReplacement{
		Code:    code,
		Subject: cloneFeedbackSubject(subject),
	})
	return next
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
	switch f.Resolution() {
	case api.ToolResultOutcomeError, api.ToolResultOutcomeRejected:
		return f.PrimaryCode() == ""
	default:
		return false
	}
}

// PrimaryCode drives card selection.
func (f ToolResultFacts) PrimaryCode() string {
	if len(f.Codes) == 0 {
		return ""
	}
	return f.Codes[0]
}

// HasCode reports whether code was already raised against this result.
func (f ToolResultFacts) HasCode(code string) bool {
	code = strings.TrimSpace(code)
	if code == "" {
		return false
	}
	for _, existing := range f.Codes {
		if existing == code {
			return true
		}
	}
	return false
}

// WithCode adds a code once.
func (f ToolResultFacts) WithCode(code string) ToolResultFacts {
	if f.HasCode(code) {
		return f
	}
	return f.WithFeedback(code, nil, nil)
}

// RenderedCode reports whether the output already carries code's copy.
func (f ToolResultFacts) RenderedCode(code string) bool {
	return slices.Contains(f.Rendered, strings.TrimSpace(code))
}

// WithRendered raises code and records that its copy is in the output.
func (f ToolResultFacts) WithRendered(code string) ToolResultFacts {
	code = strings.TrimSpace(code)
	next := f.WithCode(code)
	if code == "" || next.RenderedCode(code) {
		return next
	}
	next.Rendered = append(slices.Clone(next.Rendered), code)
	return next
}

// WithFeedback raises one code with its details and subject.
func (f ToolResultFacts) WithFeedback(code string, details map[string]any, subject *api.FeedbackSubject) ToolResultFacts {
	return f.withFeedback(api.ToolFeedback{Code: code, Details: details, Subject: subject})
}

// WithInlineAdvisory retains the screened facts of one optional warning whose
// model delivery was decided by the host's post-invocation budget.
func (f ToolResultFacts) WithInlineAdvisory(code string, details map[string]any, subject *api.FeedbackSubject) ToolResultFacts {
	return f.withFeedback(api.ToolFeedback{Code: code, Details: details, Subject: subject, AdvisoryInlineOnly: true})
}

func (f ToolResultFacts) withFeedback(item api.ToolFeedback) ToolResultFacts {
	item.Code = strings.TrimSpace(item.Code)
	if item.Code == "" {
		return f
	}
	if len(item.Details) == 0 {
		item.Details = nil
	}
	for _, prior := range f.Feedback {
		if prior.Code == item.Code && reflect.DeepEqual(prior, item) {
			return f
		}
	}
	next := f
	if !f.HasCode(item.Code) {
		next.Codes = append(append(make([]string, 0, len(f.Codes)+1), f.Codes...), item.Code)
	}
	next.Feedback = append(append(make([]api.ToolFeedback, 0, len(f.Feedback)+1), f.Feedback...), cloneFeedback(item))
	return next
}

func cloneFeedback(item api.ToolFeedback) api.ToolFeedback {
	item.Details = cloneDetails(item.Details)
	item.Subject = cloneFeedbackSubject(item.Subject)
	return item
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
		next = next.withFeedback(feedback)
	}
	for _, code := range other.Rendered {
		next = next.WithRendered(code)
	}
	for _, rep := range other.ReplacedFeedback {
		next = next.WithReplacedFeedback(rep.Code, rep.Subject)
	}
	next = next.WithPythonReferencePlaces(other.PythonUnresolvedPlaces...)
	next.Confine = f.Confine.Merge(other.Confine)
	next.CommandExitedZero = f.CommandExitedZero || other.CommandExitedZero
	if other.IndexWatch.Active() {
		next.IndexWatch = other.IndexWatch
	}
	next.SourceNav = f.SourceNav.Merge(other.SourceNav)
	return next
}

// FeedbackFor returns the observation for code.
func (f ToolResultFacts) FeedbackFor(code string) api.ToolFeedback {
	for _, item := range f.Feedback {
		if item.Code == code {
			return item
		}
	}
	return api.ToolFeedback{Code: code}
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
