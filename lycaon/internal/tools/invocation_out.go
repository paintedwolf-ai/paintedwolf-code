package tools

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// ErrChangedFilesSpoolIncomplete reports that an overflow spool encountered a
// write or merge error and cannot supply a complete effect list.
var ErrChangedFilesSpoolIncomplete = errors.New("changed files overflow spool is incomplete")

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

// MergeScope names the seam a child's outputs cross.
type MergeScope int

const (
	// MergeStageOK forwards a completed stage's feedback and confinement.
	MergeStageOK MergeScope = iota
	// MergeStageFailed forwards completed effects and published Python reference places.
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
// only with the whole program.
func (o *ToolInvocationOut) MergeChild(child *ToolInvocationOut, scope MergeScope) {
	if o == nil || child == nil || o == child {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	child.mu.Lock()
	defer child.mu.Unlock()
	for _, edit := range child.FileEdits {
		o.RecordFileEdit(edit)
	}
	o.FileEdits, o.FileEditsOmitted = o.omittedFileEdits.Merge(o.FileEdits, o.FileEditsOmitted, &child.omittedFileEdits, child.FileEditsOmitted)
	if context := child.SourceContext; context != nil {
		for _, target := range context.Locations {
			o.recordSourceLocation(target)
		}
		if context.Truncated {
			o.truncateSourceContext()
		}
	}
	if child.ChangedFilesIncomplete {
		o.ChangedFilesIncomplete = true
		o.truncateSourceContext()
	}
	for _, path := range child.ChangedFiles {
		o.recordChangedFile(path)
	}
	if child.changedFilesSpool != nil {
		err := walkChangedFilesSpool(child.changedFilesSpool, func(path string) error {
			o.recordChangedFile(path)
			return nil
		})
		_ = child.changedFilesSpool.Close()
		child.changedFilesSpool = nil
		if err != nil {
			o.ChangedFilesIncomplete = true
			o.truncateSourceContext()
		}
	} else if child.ChangedFilesOmitted > 0 {
		o.ChangedFilesOmitted += child.ChangedFilesOmitted
		o.truncateSourceContext()
	}
	o.SourceReads = append(o.SourceReads, child.SourceReads...)
	for _, tag := range child.SourceDeliveries {
		o.addSourceDelivery(tag)
	}
	if child.Listener != nil {
		o.Listener = child.Listener
	}
	if child.ExternalAccess != nil {
		o.ExternalAccess = child.ExternalAccess
	}
	if child.PlanItemCompleted() {
		o.MarkPlanItemCompleted()
	}
	switch scope {
	case MergeStageOK:
		for _, item := range child.Facts.Feedback {
			o.Facts = o.Facts.WithFeedback(item.Code, item.Details, item.Subject)
		}
		o.Facts.Confine = o.Facts.Confine.Merge(child.Facts.Confine)
		fallthrough // Both outcomes retain the published reference places.
	case MergeStageFailed:
		o.Facts = o.Facts.WithPythonReferencePlaces(child.Facts.PythonUnresolvedPlaces...)
	case MergeProgram:
		o.Facts = o.Facts.Merge(child.Facts)
		o.CommandStarted = o.CommandStarted || child.CommandStarted
		if child.CommandDeliveryReject != nil {
			o.CommandDeliveryReject = child.CommandDeliveryReject
		}
	}
}

// TakeCommitted drains the effects recorded so far into a new value.
func (o *ToolInvocationOut) TakeCommitted() *ToolInvocationOut {
	taken := &ToolInvocationOut{}
	if o == nil {
		return taken
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	taken.FileEdits, o.FileEdits = o.FileEdits, nil
	taken.FileEditsOmitted, o.FileEditsOmitted = o.FileEditsOmitted, 0
	taken.omittedFileEdits = o.omittedFileEdits.TakeCommitted()
	taken.SourceContext, o.SourceContext = o.SourceContext, nil
	taken.sourceLocations, o.sourceLocations = o.sourceLocations, nil
	taken.ChangedFiles, o.ChangedFiles = o.ChangedFiles, nil
	taken.ChangedFilesOmitted, o.ChangedFilesOmitted = o.ChangedFilesOmitted, 0
	taken.ChangedFilesIncomplete, o.ChangedFilesIncomplete = o.ChangedFilesIncomplete, false
	taken.changedFilesSeen, o.changedFilesSeen = o.changedFilesSeen, nil
	taken.changedFilesSpool, o.changedFilesSpool = o.changedFilesSpool, nil
	taken.SourceReads, o.SourceReads = o.SourceReads, nil
	taken.SourceDeliveries, o.SourceDeliveries = o.SourceDeliveries, nil
	taken.Listener, o.Listener = o.Listener, nil
	taken.ExternalAccess, o.ExternalAccess = o.ExternalAccess, nil
	if o.planItemCompleted.Swap(false) {
		taken.MarkPlanItemCompleted()
	}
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
func (o *ToolInvocationOut) RecordChangedFile(absPath string) {
	o.WithLock(func(o *ToolInvocationOut) { o.recordChangedFile(absPath) })
}

func (o *ToolInvocationOut) recordChangedFile(absPath string) {
	if absPath == "" {
		return
	}
	if _, exists := o.changedFilesSeen[absPath]; exists {
		return
	}
	if len(o.ChangedFiles) >= MaxChangedFiles {
		o.ChangedFilesOmitted++
		o.truncateSourceContext()
		o.spillChangedFile(absPath)
		return
	}
	if o.changedFilesSeen == nil {
		o.changedFilesSeen = make(map[string]struct{})
	}
	o.changedFilesSeen[absPath] = struct{}{}
	o.ChangedFiles = append(o.ChangedFiles, absPath)
}

func (o *ToolInvocationOut) spillChangedFile(absPath string) {
	if o.ChangedFilesIncomplete {
		return
	}
	if o.changedFilesSpool == nil {
		openSpool := o.changedFilesSpoolOpen
		if openSpool == nil {
			openSpool = scratch.NewByteSpool
		}
		spool, err := openSpool()
		if err != nil {
			o.ChangedFilesIncomplete = true
			return
		}
		o.changedFilesSpool = spool
	}
	encoded, err := literaljson.Marshal(absPath)
	if err != nil {
		o.ChangedFilesIncomplete = true
		return
	}
	if _, err := o.changedFilesSpool.Write(append(encoded, '\n')); err != nil {
		o.ChangedFilesIncomplete = true
	}
}

// WalkChangedFiles invokes fn for each recorded completed file effect path in
// effect order, streaming any entries spilled beyond MaxChangedFiles without
// loading them all into memory. Returns ErrChangedFilesSpoolIncomplete if any
// spill write or child spool merge failed.
func (o *ToolInvocationOut) WalkChangedFiles(fn func(absPath string) error) error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	if o.ChangedFilesIncomplete {
		o.mu.Unlock()
		return ErrChangedFilesSpoolIncomplete
	}
	prefix := append([]string(nil), o.ChangedFiles...)
	var reader *io.SectionReader
	if o.changedFilesSpool != nil {
		r, err := o.changedFilesSpool.Reader()
		if err != nil {
			o.ChangedFilesIncomplete = true
			o.mu.Unlock()
			return err
		}
		reader = r
	}
	o.mu.Unlock()

	for _, path := range prefix {
		if err := fn(path); err != nil {
			return err
		}
	}
	if reader == nil {
		return nil
	}
	return walkChangedFilesReader(reader, fn)
}

// WalkSpilledChangedFiles invokes fn only for entries spilled past
// MaxChangedFiles, streaming from the anonymous spool file.
func (o *ToolInvocationOut) WalkSpilledChangedFiles(fn func(absPath string) error) error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	if o.ChangedFilesIncomplete {
		o.mu.Unlock()
		return ErrChangedFilesSpoolIncomplete
	}
	if o.changedFilesSpool == nil {
		o.mu.Unlock()
		return nil
	}
	reader, err := o.changedFilesSpool.Reader()
	if err != nil {
		o.ChangedFilesIncomplete = true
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
	spool := o.changedFilesSpool
	o.changedFilesSpool = nil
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

// TruncateSourceContext marks the invocation's SourceContext as truncated so
// incomplete lists cannot establish unique bare-name abbreviations.
func (o *ToolInvocationOut) TruncateSourceContext() {
	o.WithLock(func(o *ToolInvocationOut) { o.truncateSourceContext() })
}

func (o *ToolInvocationOut) truncateSourceContext() {
	if o.SourceContext == nil {
		o.SourceContext = &api.SourceContext{Locations: []api.NavigationTarget{}}
	}
	o.SourceContext.Truncated = true
}
