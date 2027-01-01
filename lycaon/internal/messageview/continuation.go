package messageview

import (
	"slices"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// IsCompactionSummary identifies a single continuation summary part.
func IsCompactionSummary(parts []api.MessageContentPart) bool {
	return len(parts) == 1 && parts[0].Source == api.ContentSourceCompactionSummary
}

// ContinuationFormat identifies a rebuildable history projection.
const ContinuationFormat = 5

// MaxCompactionRevisionLag bounds source validation before a projection is rebuilt.
const MaxCompactionRevisionLag int64 = 4096

// MaxCompactionRows bounds persisted projections independently of transcript length.
const MaxCompactionRows = 4096

// Continuation levels, from the most to the least detail. The references
// level keeps only references to earlier rows.
const (
	ContinuationLevelDetailed   = "detailed"
	ContinuationLevelCompact    = "compact"
	ContinuationLevelReferences = "references"
)

// ContinuationLevels lists every level in render preference order.
func ContinuationLevels() []string {
	return []string{ContinuationLevelDetailed, ContinuationLevelCompact, ContinuationLevelReferences}
}

// Continuation reasons. References-only records a continuation without a
// usable summary.
const (
	ContinuationReasonSummarized     = "summarized"
	ContinuationReasonReferencesOnly = "references_only"
)

// ContinuationSource dispositions record how each compacted observation is
// represented in the continuation record.
const (
	ContinuationSourceReference      = "reference"
	ContinuationSourcePartialSummary = "partial_summary_and_reference"
	ContinuationSourceSummary        = "summary_and_reference"
	ContinuationSourceDeleted        = "source_deleted"
	ContinuationSourceExcluded       = "source_excluded"
)

// Continuation covers canonical observations independently of summary quality.
type Continuation struct {
	Level              string               `json:"level"`
	Format             int                  `json:"format"`
	SummaryThroughOrd  int64                `json:"summary_through_ord"`
	ThroughOrd         int64                `json:"through_ord"`
	UnsummarizedGapOrd int64                `json:"unsummarized_gap_ord,omitempty"`
	NextSummaryPageID  uint64               `json:"next_summary_page_id,omitempty"`
	RemovedRows        int                  `json:"removed_rows"`
	Summary            ContinuationSummary  `json:"summary"`
	Sources            []ContinuationSource `json:"sources"`
	Receiver           string               `json:"receiver"`
	Window             int                  `json:"window"`
	RenderTokens       int                  `json:"render_tokens,omitempty"`
	Reason             string               `json:"reason"`
}

// HasSummary reports whether any page's findings survive in the record.
func (c *Continuation) HasSummary() bool {
	return len(c.Summary.Facts)+len(c.Summary.Completed)+len(c.Summary.Reacquire) > 0
}

// ContinuationSummaryPage identifies one summarized page and the transcript
// ordinals it read.
type ContinuationSummaryPage struct {
	StartOrd int64  `json:"start_ord"`
	EndOrd   int64  `json:"end_ord"`
	PageID   uint64 `json:"page_id,omitempty"`
}

// ContinuationSummaryItem records one model-authored clue and the newest page
// that stated it. EarlierPages lists the other pages that stated the same.
type ContinuationSummaryItem struct {
	Text         string                    `json:"text"`
	StartOrd     int64                     `json:"start_ord"`
	EndOrd       int64                     `json:"end_ord"`
	PageID       uint64                    `json:"page_id,omitempty"`
	EarlierPages []ContinuationSummaryPage `json:"earlier_pages,omitempty"`
}

// Pages lists every page the item rests on, its newest last.
func (i ContinuationSummaryItem) Pages() []ContinuationSummaryPage {
	pages := append([]ContinuationSummaryPage(nil), i.EarlierPages...)
	return append(pages, ContinuationSummaryPage{StartOrd: i.StartOrd, EndOrd: i.EndOrd, PageID: i.PageID})
}

// RestingAlsoOn returns the item with earlier pages added to those it rests on.
func (i ContinuationSummaryItem) RestingAlsoOn(earlier []ContinuationSummaryPage) ContinuationSummaryItem {
	pages := i.Pages()
	var added []ContinuationSummaryPage
	for _, page := range earlier {
		if !slices.Contains(pages, page) {
			added = append(added, page)
		}
	}
	i.EarlierPages = append(added, i.EarlierPages...)
	return i
}

// ContinuationSummary contains model-authored navigation clues, not host state.
type ContinuationSummary struct {
	Facts     []ContinuationSummaryItem `json:"facts"`
	Completed []ContinuationSummaryItem `json:"completed"`
	Reacquire []ContinuationSummaryItem `json:"reacquire"`
}

// ContinuationSource records the disposition of one removed observation.
type ContinuationSource struct {
	MessageID       string                 `json:"message_id"`
	Ord             int64                  `json:"ord"`
	Command         string                 `json:"command,omitempty"`
	Conclusion      string                 `json:"conclusion,omitempty"`
	Tool            string                 `json:"tool,omitempty"`
	Handles         []string               `json:"handles,omitempty"`
	Disposition     string                 `json:"disposition"`
	SummaryPages    []uint64               `json:"summary_pages,omitempty"`
	SummaryComplete bool                   `json:"summary_complete,omitempty"`
	SummaryEvicted  bool                   `json:"summary_evicted,omitempty"`
	Tokens          int                    `json:"tokens"`
	Execution       *ContinuationExecution `json:"execution,omitempty"`
}

// HasRecordedDetail identifies a command or report with a recorded observation.
func (s ContinuationSource) HasRecordedDetail() bool {
	return s.Conclusion != "" || s.Command != "" || toolcontract.StoredProgramResultTool(s.Tool) && s.Execution != nil
}

// IsTerminalReference marks rows that cannot contribute to a summary.
func (s ContinuationSource) IsTerminalReference() bool {
	return s.Disposition == ContinuationSourceDeleted || s.Disposition == ContinuationSourceExcluded
}

// IsPendingReference excludes sources whose previous summary has been evicted.
func (s ContinuationSource) IsPendingReference() bool {
	return s.Disposition == ContinuationSourceReference && !s.SummaryEvicted
}

// CloneContinuation separates an accepted projection from mutable consumers.
func CloneContinuation(record *Continuation) *Continuation {
	if record == nil {
		return nil
	}
	copy := *record
	copy.Summary.Facts = cloneSummaryItems(record.Summary.Facts)
	copy.Summary.Completed = cloneSummaryItems(record.Summary.Completed)
	copy.Summary.Reacquire = cloneSummaryItems(record.Summary.Reacquire)
	copy.Sources = append([]ContinuationSource(nil), record.Sources...)
	for i := range copy.Sources {
		copy.Sources[i].Handles = append([]string(nil), record.Sources[i].Handles...)
		copy.Sources[i].SummaryPages = append([]uint64(nil), record.Sources[i].SummaryPages...)
		if record.Sources[i].Execution != nil {
			execution := *record.Sources[i].Execution
			if execution.ExitCode != nil {
				code := *execution.ExitCode
				execution.ExitCode = &code
			}
			execution.BackgroundHandles = append([]string(nil), execution.BackgroundHandles...)
			if execution.Effects != nil {
				effects := *execution.Effects
				execution.Effects = &effects
			}
			copy.Sources[i].Execution = &execution
		}
	}
	return &copy
}

func cloneSummaryItems(items []ContinuationSummaryItem) []ContinuationSummaryItem {
	out := append([]ContinuationSummaryItem(nil), items...)
	for i := range out {
		out[i].EarlierPages = append([]ContinuationSummaryPage(nil), items[i].EarlierPages...)
	}
	return out
}

// ContinuationEffects retains the program owner’s recorded effect counts.
type ContinuationEffects struct {
	Completed int `json:"completed"`
	Uncertain int `json:"uncertain"`
}

// ContinuationExecution preserves recorded outcomes independently of summary prose.
type ContinuationExecution struct {
	Effects           *ContinuationEffects `json:"effects,omitempty"`
	BackgroundHandles []string             `json:"background_handles,omitempty"`
	CallID            string               `json:"call_id"`
	ReceiptID         string               `json:"receipt_id,omitempty"`
	Outcome           string               `json:"outcome,omitempty"`
	Status            string               `json:"status,omitempty"`
	Invoked           *bool                `json:"invoked"`
	SourceRevision    string               `json:"source_revision,omitempty"`
	SourceVerdict     string               `json:"source_verdict,omitempty"`
	ProcessHandle     string               `json:"process_handle,omitempty"`
	ProgramID         string               `json:"program_id,omitempty"`
	ProgramSource     string               `json:"program_source,omitempty"`
	ProgramState      string               `json:"program_state,omitempty"`
	ExitCode          *int                 `json:"exit_code,omitempty"`
	StopCode          string               `json:"stop_code,omitempty"`
}
