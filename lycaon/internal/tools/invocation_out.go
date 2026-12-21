package tools

import (
	"bytes"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/pkg/api"
)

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
		nav := child.Facts.SourceNav
		nav.Writes = nil
		o.Facts.SourceNav = o.Facts.SourceNav.Merge(nav)
		fallthrough // Both outcomes retain committed writes and published reference places.
	case MergeStageFailed:
		o.mergeSourceWrites(child)
		o.Facts = o.Facts.WithPythonReferencePlaces(child.Facts.PythonUnresolvedPlaces...)
	case MergeProgram:
		facts := child.Facts
		facts.SourceNav.Writes = nil
		o.Facts = o.Facts.Merge(facts)
		o.mergeSourceWrites(child)
		if o.Facts.SourceNav.InvocationID == "" && len(o.Facts.SourceNav.Writes) > 0 {
			o.Facts.SourceNav.InvocationID = child.Facts.SourceNav.InvocationID
		}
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
	// A parked or promoted program can still change the same paths.
	// Publish durable effects, never optional advice about a partial chain.
	o.DiscardSourceWrites()
	taken.FileEdits, o.FileEdits = o.FileEdits, nil
	taken.FileEditsOmitted, o.FileEditsOmitted = o.FileEditsOmitted, 0
	taken.omittedFileEdits = o.omittedFileEdits.TakeCommitted()
	taken.SourceContext, o.SourceContext = o.SourceContext, nil
	taken.sourceLocations, o.sourceLocations = o.sourceLocations, nil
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

// RecordSourceWrite snapshots a committed mutation before its producer releases
// the input buffers. Keep nil (unknown) distinct from a known empty revision.
func (o *ToolInvocationOut) RecordSourceWrite(invocationID string, write guidance.SourceNavCommittedWrite) {
	if !o.reserveSourceWrite(write) {
		return
	}
	write.BeforeBytes = bytes.Clone(write.BeforeBytes)
	write.AfterBytes = bytes.Clone(write.AfterBytes)
	nav := &o.Facts.SourceNav
	if nav.InvocationID == "" {
		nav.InvocationID = invocationID
	}
	nav.Writes = append(nav.Writes, write)
}

// DiscardSourceWrites permanently suppresses this program's optional write
// advice. An incomplete chain could describe a superseded intermediate state.
func (o *ToolInvocationOut) DiscardSourceWrites() {
	o.sourceWritesIncomplete = true
	o.Facts.SourceNav.Writes = nil
}

func (o *ToolInvocationOut) reserveSourceWrite(write guidance.SourceNavCommittedWrite) bool {
	if o.sourceWritesIncomplete {
		return false
	}
	n := len(write.BeforeBytes) + len(write.AfterBytes)
	if len(o.Facts.SourceNav.Writes) >= api.MaxFileEdits || n > api.MaxFileEditBytes-o.sourceWriteBytes {
		o.DiscardSourceWrites()
		return false
	}
	o.sourceWriteBytes += n
	return true
}

// Keep commit order, including repeated transitions (A→B→A→B). A child's
// private reads and execution ID do not belong to the program's delivery.
func (o *ToolInvocationOut) mergeSourceWrites(child *ToolInvocationOut) {
	if child.sourceWritesIncomplete {
		o.DiscardSourceWrites()
		return
	}
	for _, write := range child.Facts.SourceNav.Writes {
		if !o.reserveSourceWrite(write) {
			return
		}
		o.Facts.SourceNav.Writes = append(o.Facts.SourceNav.Writes, write)
	}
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

func (o *ToolInvocationOut) truncateSourceContext() {
	if o.SourceContext == nil {
		o.SourceContext = &api.SourceContext{Locations: []api.NavigationTarget{}}
	}
	o.SourceContext.Truncated = true
}
