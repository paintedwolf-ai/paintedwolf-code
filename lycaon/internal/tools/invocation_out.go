package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// ErrChangedFilesSpoolIncomplete reports that an overflow spool encountered a
// write or merge error and cannot supply a complete effect list.
var ErrChangedFilesSpoolIncomplete = errors.New("changed files overflow spool is incomplete")

// ChangedFilesState holds observed completed file effect paths in effect order,
// capped in memory at MaxChangedFiles with overflow spilled to an anonymous spool.
type ChangedFilesState struct {
	// Paths holds observed completed file effect paths in effect order,
	// capped in memory at MaxChangedFiles; overflow spills to spool.
	Paths []string
	// Omitted counts completed file effects past MaxChangedFiles.
	Omitted int
	// Incomplete is sticky when spilling or merging overflow paths fails so
	// callers never advertise an incomplete overflow file as complete.
	Incomplete bool

	seen  map[string]struct{}
	spool *scratch.ByteSpool
}

// ProgramRefusalVisibility records the refusal code and whether it preceded admission.
type ProgramRefusalVisibility struct {
	Code            string
	BeforeAdmission bool
}

// MarkProgramProgressPublished keeps a published live program visible at settlement.
func (o *ToolInvocationOut) MarkProgramProgressPublished() {
	if o != nil {
		o.programProgressPublished.Store(true)
	}
}

// ProgramProgressPublished reports whether a live program frame was emitted.
func (o *ToolInvocationOut) ProgramProgressPublished() bool {
	return o != nil && o.programProgressPublished.Load()
}

// MarkPlanItemCompleted records a committed pending-to-done checklist transition.
func (o *ToolInvocationOut) MarkPlanItemCompleted() {
	if o != nil {
		o.planItemCompleted.Store(true)
	}
}

// PlanItemCompleted reports whether this invocation committed a pending-to-done checklist transition.
func (o *ToolInvocationOut) PlanItemCompleted() bool {
	return o != nil && o.planItemCompleted.Load()
}

// MarkPendingLanding notes that this call queued a landings row to run at
// command end.
func (o *ToolInvocationOut) MarkPendingLanding() {
	if o == nil {
		return
	}
	o.WithLock(func(o *ToolInvocationOut) { o.pendingLanding = true })
}

// HasPendingLanding reports whether a landing is queued to run at command end.
func (o *ToolInvocationOut) HasPendingLanding() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.pendingLanding
}

// RecordReadAfterPendingLanding records project-relative paths read by a later
// stage of the same command after a landing was queued.
func (o *ToolInvocationOut) RecordReadAfterPendingLanding(paths ...string) {
	if o == nil || len(paths) == 0 {
		return
	}
	o.WithLock(func(o *ToolInvocationOut) {
		if !o.pendingLanding {
			return
		}
		for _, p := range paths {
			if p != "" && !slices.Contains(o.readsAfterPendingLanding, p) {
				o.readsAfterPendingLanding = append(o.readsAfterPendingLanding, p)
			}
		}
	})
}

// ReadsAfterPendingLanding returns the project-relative paths read after a
// landing was queued in this command.
func (o *ToolInvocationOut) ReadsAfterPendingLanding() []string {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.readsAfterPendingLanding)
}

// MergeScope names the seam a child's outputs cross.
type MergeScope int

const (
	// MergeStageOK forwards a completed stage's feedback and confinement.
	MergeStageOK MergeScope = iota
	// MergeStageFailed forwards completed effects and observations, including system refusals.
	MergeStageFailed
	// MergeProgram forwards a program's whole outcome to its call.
	MergeProgram
)

// MaxSourceDeliveryTags bounds a result's tags. A wide search would otherwise print
// one for every match; its records stay citable by path.
const MaxSourceDeliveryTags = 16

// MaxChangedFiles caps in-memory collected completed file effect paths per
// invocation, matching api.MaxSourceContextLocations so memory stays strictly
// bounded across collection and child merges.
const MaxChangedFiles = api.MaxSourceContextLocations

// MergeChild moves a child's outputs onto o. Effects that already happened
// always cross. Advisory facts cross by scope. Program settlement facts cross
// only with the whole program. Shown ends stay with the child: only whoever
// returns a result knows whether it shows them.
func (o *ToolInvocationOut) MergeChild(ctx context.Context, child *ToolInvocationOut, scope MergeScope) {
	if o == nil || child == nil || o == child {
		return
	}
	// Runs once the locks below are free.
	defer func() {
		if store := o.storeEdits.Load(); store != nil {
			(*store)(ctx)
		}
	}()
	o.mu.Lock()
	defer o.mu.Unlock()
	child.mu.Lock()
	defer child.mu.Unlock()
	edits := &ToolInvocationOut{}
	child.moveEditsLocked(edits)
	for _, edit := range edits.FileEdits {
		o.RecordFileEdit(edit)
	}
	o.FileEdits, o.OmittedEdits.Count = o.OmittedEdits.Files.Merge(o.FileEdits, o.OmittedEdits.Count, &edits.OmittedEdits.Files, edits.OmittedEdits.Count)
	o.written.Merge(child.written.Take())
	// The child keeps them: a job it started can still quote a file it wrote.
	o.writtenSecrets = append(o.writtenSecrets, child.writtenSecrets...)
	if context := edits.SourceContext; context != nil {
		for _, target := range context.Locations {
			o.recordSourceLocation(target)
		}
		if context.Truncated {
			o.truncateSourceContext()
		}
	}
	o.filesChanged = o.filesChanged || edits.filesChanged
	if child.ChangedFiles.Incomplete {
		o.ChangedFiles.Incomplete = true
		o.truncateSourceContext()
	}
	for _, path := range child.ChangedFiles.Paths {
		o.recordChangedFile(ctx, path)
	}
	if child.ChangedFiles.spool != nil {
		err := walkChangedFilesSpool(child.ChangedFiles.spool, func(path string) error {
			o.recordChangedFile(ctx, path)
			return nil
		})
		_ = child.ChangedFiles.spool.Close()
		child.ChangedFiles.spool = nil
		if err != nil {
			o.ChangedFiles.Incomplete = true
			o.truncateSourceContext()
		}
	} else if child.ChangedFiles.Omitted > 0 {
		o.ChangedFiles.Omitted += child.ChangedFiles.Omitted
		o.truncateSourceContext()
	}
	for _, name := range child.changedDatabases {
		o.changedDatabases = appendNew(o.changedDatabases, name)
	}
	for _, name := range child.recordsWritten {
		o.recordsWritten = appendNew(o.recordsWritten, name)
	}
	o.operations, child.operations = append(o.operations, child.operations...), nil
	o.workerStarts, child.workerStarts = api.AddWorkerStarts(o.workerStarts, child.workerStarts...), nil
	o.notes, child.notes = append(o.notes, child.notes...), nil
	o.addOverlayPromotion(child.OverlayPromotion)
	child.OverlayPromotion = nil
	o.SourceReads = append(o.SourceReads, child.SourceReads...)
	if o.pendingLanding {
		for _, read := range child.SourceReads {
			if p := strings.TrimSpace(read.Target.Path); p != "" {
				p = filepath.ToSlash(filepath.Clean(p))
				if p != "" && !slices.Contains(o.readsAfterPendingLanding, p) {
					o.readsAfterPendingLanding = append(o.readsAfterPendingLanding, p)
				}
			}
		}
	}
	for _, tag := range child.SourceDeliveries {
		o.addSourceDelivery(tag)
	}
	for _, read := range child.RecordDeliveries.Uncredited {
		o.addUncreditedRecordRead(read)
	}
	for _, pin := range child.RecordDeliveries.Emitted {
		o.addEmittedRecordPin(pin)
	}
	o.RecordDeliveries.Ends = append(o.RecordDeliveries.Ends, child.RecordDeliveries.Ends...)
	if child.WorkerReport != nil {
		o.WorkerReport = child.WorkerReport
	}
	if child.Listener != nil {
		o.Listener = child.Listener
	}
	if child.ExternalAccess != nil {
		o.ExternalAccess = child.ExternalAccess
	}
	if o.TurnEffect == nil {
		o.TurnEffect = child.TurnEffect
	}
	if child.PlanItemCompleted() {
		o.MarkPlanItemCompleted()
	}
	o.Command.Signaled = append(o.Command.Signaled, child.Command.Signaled...)
	child.Command.Signaled = nil
	switch scope {
	case MergeStageOK:
		for _, item := range child.Facts.Feedback {
			if code, ok := child.Facts.CodeOf(item.Code); ok {
				o.Facts = o.Facts.WithFeedback(code, item.Details, item.Subject)
			}
		}
		o.Facts.Confine = o.Facts.Confine.Merge(child.Facts.Confine)
		fallthrough // Both outcomes retain the published reference places.
	case MergeStageFailed:
		o.Facts = o.Facts.WithPythonReferencePlaces(child.Facts.PythonUnresolvedPlaces...)
		o.Facts = o.Facts.WithPythonOutsidePaths(child.Facts.PythonOutsidePaths)
		o.Facts = o.Facts.WithLostVersion(child.Facts.LostVersion)
		o.Facts = o.Facts.WithSystemRefusal(child.Facts.SystemRefusal)
		o.Facts = o.Facts.WithLeftOut(child.Facts.LeftOut...)
		o.Facts.LeftOutMore = o.Facts.LeftOutMore || child.Facts.LeftOutMore
		o.Facts = o.Facts.WithRowSecrets(child.Facts.RowSecrets)
		o.Facts = o.Facts.WithRowWrites(child.Facts.RowWrites...)
		o.Facts = o.Facts.WithWorkflowAdvanced(child.Facts.WorkflowAdvanced)
		o.Facts = o.Facts.WithResultWorkers(child.Facts.ResultWorkers...).WithScratchWorkers(child.Facts.ScratchWorkers...)
		o.Facts = o.Facts.WithReadBeforeLanding(child.Facts.ReadBeforeLanding...)
		o.Facts = o.Facts.WithRecordOutcomeNotices(child.Facts.RecordOutcomeNotices...)
		if child.Facts.RecordOutcomesUnknown {
			o.Facts = o.Facts.WithRecordOutcomesUnknown(child.Facts.RecordOutcomeUnknownRelations...)
		}
	case MergeProgram:
		o.Facts = o.Facts.Merge(child.Facts)
		child.Facts.Codes, child.Facts.Feedback = nil, nil
		o.Command.Started = o.Command.Started || child.Command.Started
		o.Command.ChangedNothing = child.Command.ChangedNothing
		o.ShownFires = append(o.ShownFires, child.ShownFires...)
		child.ShownFires = nil
		if child.pendingLanding {
			o.pendingLanding = true
		}
		for _, p := range child.readsAfterPendingLanding {
			if p != "" && !slices.Contains(o.readsAfterPendingLanding, p) {
				o.readsAfterPendingLanding = append(o.readsAfterPendingLanding, p)
			}
		}
	}
}

// TakeCommitted drains the effects recorded so far into a new value. It leaves
// the shown ends, which belong to the result that shows them: a program that
// leaves its call has not returned one yet.
func (o *ToolInvocationOut) TakeCommitted() *ToolInvocationOut {
	taken := &ToolInvocationOut{}
	if o == nil {
		return taken
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.moveEditsLocked(taken)
	taken.written = o.written.Take()
	// A later part can quote a file that this one wrote.
	taken.writtenSecrets = slices.Clone(o.writtenSecrets)
	taken.ChangedFiles = o.ChangedFiles
	o.ChangedFiles = ChangedFilesState{}
	taken.changedDatabases, o.changedDatabases = o.changedDatabases, nil
	taken.recordsWritten, o.recordsWritten = o.recordsWritten, nil
	taken.operations, o.operations = o.operations, nil
	taken.workerStarts, o.workerStarts = o.workerStarts, nil
	taken.notes, o.notes = o.notes, nil
	taken.SourceReads, o.SourceReads = o.SourceReads, nil
	taken.SourceDeliveries, o.SourceDeliveries = o.SourceDeliveries, nil
	taken.RecordDeliveries, o.RecordDeliveries = o.RecordDeliveries, RecordDeliveries{}
	taken.WorkerReport, o.WorkerReport = o.WorkerReport, nil
	taken.Listener, o.Listener = o.Listener, nil
	taken.ExternalAccess, o.ExternalAccess = o.ExternalAccess, nil
	taken.TurnEffect, o.TurnEffect = o.TurnEffect, nil
	taken.OverlayPromotion, o.OverlayPromotion = o.OverlayPromotion, nil
	taken.pendingLanding = o.pendingLanding
	taken.readsAfterPendingLanding = slices.Clone(o.readsAfterPendingLanding)
	taken.Facts = o.Facts.TakeRowFacts()
	if o.planItemCompleted.Swap(false) {
		taken.MarkPlanItemCompleted()
	}
	return taken
}

// CommandOutcome says what a program that was evaluated did.
type CommandOutcome struct {
	// Started records whether any operation started.
	Started bool
	// ChangedNothing is set when the program ended and every step is recorded as
	// without effect. Unset means that something may have changed.
	ChangedNothing bool
	// Signaled lists the programs that kill and pkill signaled, in order.
	Signaled []SignaledProgram
	// EndedJobs lists the jobs whose end a wait of the program took, in order.
	EndedJobs []string
	// NotStarted lists the programs that did not start although their command
	// word was to come from a variable that is not set, in order.
	NotStarted []UnstartedProgram
}

// UnstartedProgram is a program that did not start. Program is its command word
// after expansion and Unset the variables in that word that had no value.
type UnstartedProgram struct {
	Program string   `json:"program"`
	Unset   []string `json:"unset_variables"`
	Line    int      `json:"line,omitempty"`
}

// AddUnstartedProgram records a program for the result, once however often a loop
// tried it.
func (o *ToolInvocationOut) AddUnstartedProgram(program UnstartedProgram) {
	o.WithLock(func(o *ToolInvocationOut) {
		if !slices.ContainsFunc(o.Command.NotStarted, func(seen UnstartedProgram) bool {
			return seen.Program == program.Program && seen.Line == program.Line && slices.Equal(seen.Unset, program.Unset)
		}) {
			o.Command.NotStarted = append(o.Command.NotStarted, program)
		}
	})
}

// AddEndedJob records that the program's result has to tell how a job ended.
func (o *ToolInvocationOut) AddEndedJob(handle string) {
	o.WithLock(func(o *ToolInvocationOut) {
		if !slices.Contains(o.Command.EndedJobs, handle) {
			o.Command.EndedJobs = append(o.Command.EndedJobs, handle)
		}
	})
}

// SignaledProgram is one running program that got a signal. Handle names a job
// of the session and PID a process under one. The signal is no proof of its end.
type SignaledProgram struct {
	Handle  string `json:"handle,omitempty"`
	PID     int    `json:"pid,omitempty"`
	Command string `json:"command,omitempty"`
	Signal  string `json:"signal"`
}

// ShownFire is a subscription fire that a program printed.
type ShownFire struct {
	ID string
	// Release ends its reservation once the result is stored or will not be.
	Release func()
	// LeaveWithJob records that the fire is in the output of a job, so the
	// message that tells the job's end shows it.
	LeaveWithJob func(ctx context.Context, handle string) error
}

// FireEnds names fires for the message that shows them.
func FireEnds(fires []ShownFire) []api.ShownEnd {
	ends := make([]api.ShownEnd, 0, len(fires))
	for _, fire := range fires {
		ends = append(ends, owedresults.KindWatchFire.End(fire.ID))
	}
	return ends
}

// LeaveFiresWithJob leaves fires with the job that printed them and ends their
// reservations. One that cannot be recorded is told again.
func LeaveFiresWithJob(ctx context.Context, handle string, fires []ShownFire) {
	for _, fire := range fires {
		if fire.LeaveWithJob == nil || handle == "" {
			continue
		}
		if err := fire.LeaveWithJob(ctx, handle); err != nil {
			slog.WarnContext(ctx, "a subscription's result is told again after the job that printed it", "handle", handle, "error", err)
		}
	}
	ReleaseFires(fires)
}

// ReleaseFires ends the reservations of fires.
func ReleaseFires(fires []ShownFire) {
	for _, fire := range fires {
		if fire.Release != nil {
			fire.Release()
		}
	}
}

// AddShownFire records that the result shows a subscription's fire. Storing the
// result closes the fire.
func (o *ToolInvocationOut) AddShownFire(fire ShownFire) {
	o.WithLock(func(o *ToolInvocationOut) { o.ShownFires = append(o.ShownFires, fire) })
}

// TakeShownFires drains the fires recorded so far. TakeCommitted leaves them:
// a result that says only that the program still runs shows none.
func (o *ToolInvocationOut) TakeShownFires() []ShownFire {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	taken := o.ShownFires
	o.ShownFires = nil
	return taken
}

// moveEditsLocked leaves each file edit with one holder. The omitted files stay known to o, so
// that a later edit of one is counted as a change of the same file.
func (o *ToolInvocationOut) moveEditsLocked(taken *ToolInvocationOut) {
	taken.FileEdits, o.FileEdits = o.FileEdits, nil
	taken.OmittedEdits = OmittedFileEdits{Count: o.OmittedEdits.Count, Files: o.OmittedEdits.Files.TakeCommitted()}
	o.OmittedEdits.Count = 0
	taken.filesChanged, o.filesChanged = o.filesChanged, false
	taken.SourceContext, o.SourceContext = o.SourceContext, nil
	taken.sourceLocations, o.sourceLocations = o.sourceLocations, nil
}

// StoreEditsWith hands the file edits recorded so far to store, and from then on
// those of every merged child as soon as it is merged. A program whose call has
// returned uses it, so that a stop of the host loses no finished stage's edits.
func (o *ToolInvocationOut) StoreEditsWith(ctx context.Context, store func(ctx context.Context, edits *ToolInvocationOut)) {
	run := func(ctx context.Context) {
		edits := &ToolInvocationOut{}
		o.WithLock(func(o *ToolInvocationOut) {
			if o.filesChanged || len(o.FileEdits) > 0 || o.OmittedEdits.Count != 0 {
				o.moveEditsLocked(edits)
			}
		})
		if edits.filesChanged || len(edits.FileEdits) > 0 || edits.OmittedEdits.Count != 0 {
			store(ctx, edits)
		}
	}
	o.storeEdits.Store(&run)
	run(ctx)
}

// TakeFeedback drains the observations raised so far, so that one result tells
// each of them.
func (o *ToolInvocationOut) TakeFeedback() guidance.ToolResultFacts {
	var taken guidance.ToolResultFacts
	o.WithLock(func(o *ToolInvocationOut) {
		taken.Codes, o.Facts.Codes = o.Facts.Codes, nil
		taken.Feedback, o.Facts.Feedback = o.Facts.Feedback, nil
	})
	return taken
}

// StateCardFact records a fact for the call's action card, replacing an
// earlier one of the same kind.
func (o *ToolInvocationOut) StateCardFact(fact api.ActionFact) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := range o.CardFacts {
		if o.CardFacts[i].Kind == fact.Kind {
			o.CardFacts[i] = fact
			return
		}
	}
	o.CardFacts = append(o.CardFacts, fact)
}

// WithLock runs write while no merge or take can observe o. Writers that share
// o across goroutines use it; a stage's own outputs have one writer.
func (o *ToolInvocationOut) WithLock(write func(*ToolInvocationOut)) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	write(o)
}

// AddSourceDelivery records one tag per handle, up to MaxSourceDeliveryTags.
func (o *ToolInvocationOut) AddSourceDelivery(tag SourceDeliveryTag) {
	o.WithLock(func(o *ToolInvocationOut) { o.addSourceDelivery(tag) })
}

func (o *ToolInvocationOut) addSourceDelivery(tag SourceDeliveryTag) {
	if len(o.SourceDeliveries) >= MaxSourceDeliveryTags {
		return
	}
	for _, seen := range o.SourceDeliveries {
		if seen.Handle == tag.Handle {
			return
		}
	}
	o.SourceDeliveries = append(o.SourceDeliveries, tag)
}

// AddShownEnd records that the result shows how a piece of work ended. Storing
// the result closes what the session is owed for it. Only a tool that returns
// the end itself names it; listing a record of the work does not.
func (o *ToolInvocationOut) AddShownEnd(end api.ShownEnd) {
	o.WithLock(func(o *ToolInvocationOut) {
		if end.SourceID == "" {
			return
		}
		at := slices.IndexFunc(o.ShownEnds, func(seen api.ShownEnd) bool {
			return seen.Kind == end.Kind && seen.SourceID == end.SourceID
		})
		if at < 0 {
			o.ShownEnds = append(o.ShownEnds, end)
			return
		}
		o.ShownEnds[at].Stays = o.ShownEnds[at].Stays || end.Stays
	})
}

// AddLastingEnd records an end that a shortened result still shows, because
// the result is one JSON object that states it in a value of its own.
func (o *ToolInvocationOut) AddLastingEnd(end api.ShownEnd) {
	end.Stays = true
	o.AddShownEnd(end)
}

type resultKey struct{}

// WithResult names the result that shows what runs under ctx: a program's, or
// that of a job the program started.
func WithResult(ctx context.Context, result *ToolInvocationOut) context.Context {
	return context.WithValue(ctx, resultKey{}, result)
}

// ResultOf is the result WithResult named, or nil.
func ResultOf(ctx context.Context) *ToolInvocationOut {
	result, _ := ctx.Value(resultKey{}).(*ToolInvocationOut)
	return result
}

// TakeShownEnds drains the shown ends for the result that shows them. That
// result can lose any of them when it is shortened.
func (o *ToolInvocationOut) TakeShownEnds() []api.ShownEnd {
	var taken []api.ShownEnd
	o.WithLock(func(o *ToolInvocationOut) { taken, o.ShownEnds = o.ShownEnds, nil })
	for i := range taken {
		taken[i].Stays = false
	}
	return taken
}

// AddUncreditedRecordRead records one uncredited evidence-relation read reason,
// deduplicating by (Relation, Reason).
func (o *ToolInvocationOut) AddUncreditedRecordRead(read UncreditedRecordRead) {
	o.WithLock(func(o *ToolInvocationOut) { o.addUncreditedRecordRead(read) })
}

func (o *ToolInvocationOut) addUncreditedRecordRead(read UncreditedRecordRead) {
	if read.Relation == "" || read.Reason == "" || len(o.RecordDeliveries.Uncredited) >= MaxSourceDeliveryTags {
		return
	}
	for _, seen := range o.RecordDeliveries.Uncredited {
		if seen == read {
			return
		}
	}
	o.RecordDeliveries.Uncredited = append(o.RecordDeliveries.Uncredited, read)
}

// AddEmittedRecordPin records a record pin emitted before downstream stages.
func (o *ToolInvocationOut) AddEmittedRecordPin(pin EmittedRecordPin) {
	o.WithLock(func(o *ToolInvocationOut) { o.addEmittedRecordPin(pin) })
}

func (o *ToolInvocationOut) addEmittedRecordPin(pin EmittedRecordPin) {
	if pin.SourceID == "" || pin.Relation == "" || len(o.RecordDeliveries.Emitted) >= MaxSourceDeliveryTags {
		return
	}
	for _, seen := range o.RecordDeliveries.Emitted {
		if seen.SourceID == pin.SourceID && seen.RootID == pin.RootID && seen.Sink == pin.Sink && seen.Pipe == pin.Pipe {
			return
		}
	}
	o.RecordDeliveries.Emitted = append(o.RecordDeliveries.Emitted, pin)
}

func (o *ToolInvocationOut) recordSourceLocation(target api.NavigationTarget) {
	if o.SourceContext != nil && o.SourceContext.Truncated {
		return
	}
	key := sourceref.Key(target)
	if _, exists := o.sourceLocations[key]; exists {
		return
	}
	if o.SourceContext == nil {
		o.SourceContext = &api.SourceContext{Locations: []api.NavigationTarget{}}
	}
	if len(o.SourceContext.Locations) >= api.MaxSourceContextLocations {
		o.SourceContext.Truncated = true
		return
	}
	if o.sourceLocations == nil {
		o.sourceLocations = make(map[string]struct{})
	}
	o.sourceLocations[key] = struct{}{}
	o.SourceContext.Locations = append(o.SourceContext.Locations, target)
}

// RecordChangedFile records an observed completed file effect path in effect
// order, deduplicating repeated writes to the same path.
func (o *ToolInvocationOut) RecordChangedFile(ctx context.Context, absPath string) {
	o.WithLock(func(o *ToolInvocationOut) { o.recordChangedFile(ctx, absPath) })
}

func (o *ToolInvocationOut) recordChangedFile(ctx context.Context, absPath string) {
	if absPath == "" {
		return
	}
	if _, exists := o.ChangedFiles.seen[absPath]; exists {
		return
	}
	if len(o.ChangedFiles.Paths) >= MaxChangedFiles {
		o.ChangedFiles.Omitted++
		o.truncateSourceContext()
		o.spillChangedFile(ctx, absPath)
		return
	}
	if o.ChangedFiles.seen == nil {
		o.ChangedFiles.seen = make(map[string]struct{})
	}
	o.ChangedFiles.seen[absPath] = struct{}{}
	o.ChangedFiles.Paths = append(o.ChangedFiles.Paths, absPath)
}

func (o *ToolInvocationOut) spillChangedFile(ctx context.Context, absPath string) {
	if o.ChangedFiles.Incomplete {
		return
	}
	if o.ChangedFiles.spool == nil {
		spool, err := scratch.NewByteSpool()
		if err != nil {
			o.ChangedFiles.Incomplete = true
			return
		}
		o.ChangedFiles.spool = spool
	}
	encoded, err := literaljson.Marshal(absPath)
	if err != nil {
		o.ChangedFiles.Incomplete = true
		return
	}
	if _, err := o.ChangedFiles.spool.WriteContext(ctx, append(encoded, '\n')); err != nil {
		o.ChangedFiles.Incomplete = true
	}
}

// RecordChangedDatabase names a database that the call changed.
func (o *ToolInvocationOut) RecordChangedDatabase(name string) {
	o.WithLock(func(o *ToolInvocationOut) { o.changedDatabases = appendNew(o.changedDatabases, name) })
}

// RecordWritten names a relation in which the call changed a record.
func (o *ToolInvocationOut) RecordWritten(relation string) {
	o.WithLock(func(o *ToolInvocationOut) { o.recordsWritten = appendNew(o.recordsWritten, relation) })
}

// RecordsWritten lists the relations in which the call changed a record.
func (o *ToolInvocationOut) RecordsWritten() (relations []string) {
	o.WithLock(func(o *ToolInvocationOut) { relations = slices.Clone(o.recordsWritten) })
	return relations
}

// TurnEffect is the applied record row that ends the turn of its call or parks it.
type TurnEffect struct {
	Kind api.TurnEffectKind
	// Operation is the declared write, RowID the row, and JobID the worker's job.
	Operation, RowID, JobID string
}

// SetTurnEffect records the row that decides how the call's turn goes on. The
// first one holds, because a call has at most one.
func (o *ToolInvocationOut) SetTurnEffect(effect TurnEffect) {
	o.WithLock(func(o *ToolInvocationOut) {
		if o.TurnEffect == nil {
			o.TurnEffect = &effect
		}
	})
}

// Wire is the effect as a stored result states it.
func (e *TurnEffect) Wire() *api.TurnEffect {
	if e == nil {
		return nil
	}
	return &api.TurnEffect{Kind: e.Kind, Operation: e.Operation, RowID: e.RowID, WorkerID: e.JobID}
}

// AddOverlayPromotion adds the files that one landed result changed.
func (o *ToolInvocationOut) AddOverlayPromotion(landed *api.OverlayPromotion) {
	o.WithLock(func(o *ToolInvocationOut) { o.addOverlayPromotion(landed) })
}

func (o *ToolInvocationOut) addOverlayPromotion(landed *api.OverlayPromotion) {
	o.OverlayPromotion = JoinOverlayPromotions(o.OverlayPromotion, landed)
}

// JoinOverlayPromotions is what both landings changed.
func JoinOverlayPromotions(earlier, later *api.OverlayPromotion) *api.OverlayPromotion {
	if earlier == nil {
		return later
	}
	if later == nil {
		return earlier
	}
	return &api.OverlayPromotion{Files: slices.Concat(earlier.Files, later.Files), FilesOmitted: earlier.FilesOmitted + later.FilesOmitted}
}

// RecordOperation notes a row operation that the call carried out, once for each row.
func (o *ToolInvocationOut) RecordOperation(id string) {
	o.WithLock(func(o *ToolInvocationOut) { o.operations = append(o.operations, id) })
}

// Operations are the row operations that the call carried out, in order.
func (o *ToolInvocationOut) Operations() (ids []string) {
	o.WithLock(func(o *ToolInvocationOut) { ids = slices.Clone(o.operations) })
	return ids
}

// RecordWorkerStart notes a worker that a row of the call gave a round.
func (o *ToolInvocationOut) RecordWorkerStart(started api.WorkerDispatch) {
	o.WithLock(func(o *ToolInvocationOut) { o.workerStarts = api.AddWorkerStarts(o.workerStarts, started) })
}

// WorkerStarts are the workers that rows of the call gave a round, in order.
func (o *ToolInvocationOut) WorkerStarts() (started []api.WorkerDispatch) {
	o.WithLock(func(o *ToolInvocationOut) { started = slices.Clone(o.workerStarts) })
	return started
}

// RecordNote keeps a note that a row of the call left for the coordinator.
func (o *ToolInvocationOut) RecordNote(note api.CoordinatorNote) {
	o.WithLock(func(o *ToolInvocationOut) { o.notes = append(o.notes, note) })
}

// Notes are the notes that rows of the call left for the coordinator, in order.
func (o *ToolInvocationOut) Notes() (notes []api.CoordinatorNote) {
	o.WithLock(func(o *ToolInvocationOut) { notes = slices.Clone(o.notes) })
	return notes
}

func appendNew(names []string, name string) []string {
	if name == "" || slices.Contains(names, name) {
		return names
	}
	return append(names, name)
}

// NoteFilesChanged states that the call changed a file beyond the chat's scratch folder.
func (o *ToolInvocationOut) NoteFilesChanged() {
	o.WithLock(func(o *ToolInvocationOut) { o.filesChanged = true })
}

// FilesChanged reports whether the call changed a file beyond the chat's scratch
// folder. FileEdits alone do not tell: they can lie in the scratch folder.
func (o *ToolInvocationOut) FilesChanged() (changed bool) {
	o.WithLock(func(o *ToolInvocationOut) { changed = o.filesChanged })
	return changed
}

// WalkSpilledChangedFiles invokes fn only for entries spilled past
// MaxChangedFiles, streaming from the anonymous spool file.
func (o *ToolInvocationOut) WalkSpilledChangedFiles(fn func(absPath string) error) error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	if o.ChangedFiles.Incomplete {
		o.mu.Unlock()
		return ErrChangedFilesSpoolIncomplete
	}
	if o.ChangedFiles.spool == nil {
		o.mu.Unlock()
		return nil
	}
	reader, err := o.ChangedFiles.spool.Reader()
	if err != nil {
		o.ChangedFiles.Incomplete = true
		o.mu.Unlock()
		return err
	}
	o.mu.Unlock()
	return walkChangedFilesReader(reader, fn)
}

// CloseChangedFilesSpool releases any anonymous overflow spool held by o.
func (o *ToolInvocationOut) CloseChangedFilesSpool() error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	spool := o.ChangedFiles.spool
	o.ChangedFiles.spool = nil
	o.mu.Unlock()
	if spool == nil {
		return nil
	}
	return spool.Close()
}

func walkChangedFilesSpool(spool *scratch.ByteSpool, fn func(absPath string) error) error {
	reader, err := spool.Reader()
	if err != nil {
		return err
	}
	return walkChangedFilesReader(reader, fn)
}

func walkChangedFilesReader(r io.Reader, fn func(absPath string) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 16<<10), 1<<20)
	for scanner.Scan() {
		var path string
		if err := json.Unmarshal(scanner.Bytes(), &path); err != nil {
			return err
		}
		if err := fn(path); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (o *ToolInvocationOut) truncateSourceContext() {
	if o.SourceContext == nil {
		o.SourceContext = &api.SourceContext{Locations: []api.NavigationTarget{}}
	}
	o.SourceContext.Truncated = true
}

// AdvancesWork reports whether this call's outcome moved the work forward.
// A call that explicitly advanced the plan wins; a call whose only recorded
// effect is non-advancing plan bookkeeping does not advance; any other real
// effect (such as changing a project file, a user database, or another
// relation) still counts as advancing.
func (o *ToolInvocationOut) AdvancesWork() bool {
	if o == nil {
		return true
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.Facts.WorkflowAdvanced != nil && *o.Facts.WorkflowAdvanced {
		return true
	}
	if o.hasOtherWorkEffectLocked() {
		return true
	}
	if o.Facts.WorkflowAdvanced != nil {
		return *o.Facts.WorkflowAdvanced
	}
	if o.onlyPlanRowWritesLocked() {
		return false
	}
	return true
}

func (o *ToolInvocationOut) hasOtherWorkEffectLocked() bool {
	if o.filesChanged || o.OverlayPromotion != nil || len(o.changedDatabases) > 0 ||
		len(o.workerStarts) > 0 || len(o.notes) > 0 || o.TurnEffect != nil ||
		o.WorkerReport != nil || o.pendingLanding || o.Process != nil ||
		o.Completion != nil || len(o.Command.Signaled) > 0 || len(o.Command.EndedJobs) > 0 {
		return true
	}
	for _, rel := range o.recordsWritten {
		if !isPlanProgressRelation(recordrelations.Name(rel)) {
			return true
		}
	}
	for _, w := range o.Facts.RowWrites {
		if w.Changed > 0 && !isPlanProgressRelation(w.Relation) {
			return true
		}
	}
	return false
}

func (o *ToolInvocationOut) onlyPlanRowWritesLocked() bool {
	if len(o.Facts.RowWrites) == 0 && len(o.recordsWritten) == 0 {
		return false
	}
	for _, rel := range o.recordsWritten {
		if !isPlanProgressRelation(recordrelations.Name(rel)) {
			return false
		}
	}
	for _, w := range o.Facts.RowWrites {
		if !isPlanProgressRelation(w.Relation) {
			return false
		}
	}
	return true
}

func isPlanProgressRelation(rel recordrelations.Name) bool {
	return rel == recordrelations.Plan || rel == recordrelations.PlanChecks || rel == recordrelations.ResultAcknowledgements
}
