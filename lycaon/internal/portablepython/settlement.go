package portablepython

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// FileReview answers for all file changes of one program together.
type FileReview struct {
	// Changes is what a person sees.
	Changes []api.ApprovalFileChange
	// Admit asks for every change. It changes nothing.
	Admit func(ctx context.Context) error
}

// settlement saves what one program changed in databases and project files.
// Everything that can be refused is asked and compared while nothing has
// changed. The record then says that the changes go through, and holds all that
// is needed to finish them. From there the settlement only goes forward.
type settlement struct {
	id      string
	scope   SettlementScope
	call    SettlementCall
	store   *SettlementStore
	overlay *pythondocuments.OverlayAdapter
	review  func(ctx context.Context, changes []pythondocuments.StagedFileMutation) (FileReview, error)
	// session is nil for a program without session databases.
	session *workspaceSession
}

// settlementPlan is what a program changes, and what has been prepared for it.
type settlementPlan struct {
	roots []stagedRoot
	files []pythondocuments.StagedFileMutation
	held  shell.Held
}

type stagedRoot struct {
	name     string
	stage    shell.Staging
	request  shell.PublishStagedRequest
	prepared *shell.PreparedStagedPublish
	outcome  DatabaseRootOutcome
	image    shell.PreparedImage
}

func (p *settlementPlan) release(ctx context.Context) {
	for i := range p.roots {
		p.roots[i].prepared.Release()
	}
	if p.held != nil {
		p.held.Release(ctx)
		p.held = nil
	}
}

func (s *settlement) discardedStatements() int {
	if s.session == nil {
		return 0
	}
	return s.session.discardedWrites
}

func (s *settlement) settle(ctx context.Context, clean bool) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	if s.session != nil {
		defer s.session.closeStages()
	}
	if !clean || s.copyRefused() {
		databases, report := s.discard()
		return databases, report, nil
	}
	plan := &settlementPlan{}
	if err := s.collect(plan); err != nil {
		databases, report := s.discard()
		return databases, report, err
	}
	err := s.ask(ctx, plan)
	if err == nil && len(plan.roots) == 0 && len(plan.files) == 0 {
		plan.release(ctx)
		return s.unchanged()
	}
	if err == nil {
		err = s.hold(ctx, plan)
	}
	var record SettlementRecord
	if err == nil {
		record = s.record(plan)
		err = s.store.Decide(ctx, record, plan.files)
	}
	if err != nil {
		plan.release(ctx)
		return s.refuse(ctx, plan, err)
	}
	return s.carryOut(ctx, plan, record)
}

// copyRefused reports a refused copy of protected records. The program may have
// caught the refusal and ended cleanly, and still saves nothing. Its connections
// are closed by now, so no later copy can be refused.
func (s *settlement) copyRefused() bool {
	if s.session == nil {
		return false
	}
	_, refused := s.session.copyState.Refused()
	return refused
}

// unchanged ends a program that finished cleanly and saved nothing. Rows it
// left uncommitted are gone, as with sqlite3.
func (s *settlement) unchanged() (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	s.overlay.ClearOverlay()
	report := &pythonruntime.SettlementReport{CleanCompletion: true}
	if n := s.discardedStatements(); n > 0 {
		return &DatabaseSettlement{Outcome: DatabaseDiscarded, ExecutionID: s.id, DiscardedStatements: n}, report, nil
	}
	return nil, report, nil
}

func (s *settlement) collect(plan *settlementPlan) error {
	if s.session != nil {
		roots, err := s.session.changedRoots()
		if err != nil {
			return err
		}
		plan.roots = roots
	}
	plan.files = s.overlay.SnapshotMutations()
	return nil
}

// ask gets every answer that a person or a rule can give. Files come after the
// rows: a change to rows that needs a person ends the program at once, while a
// change to files waits for the answer.
func (s *settlement) ask(ctx context.Context, plan *settlementPlan) error {
	if err := s.current(ctx); err != nil {
		return err
	}
	var files FileReview
	if len(plan.files) > 0 && s.review != nil {
		var err error
		if files, err = s.review(ctx, plan.files); err != nil {
			return err
		}
	}
	if len(plan.roots) > 0 {
		if err := s.session.askRoots(ctx, s.id, plan, files.Changes); err != nil {
			return err
		}
	}
	if files.Admit != nil {
		return files.Admit(ctx)
	}
	return nil
}

// current reports whether the program's access and the files it is based on are
// still what they were.
func (s *settlement) current(ctx context.Context) error {
	if s.session != nil {
		if err := s.session.validate(ctx); err != nil {
			return err
		}
	}
	return s.overlay.Preflight(ctx)
}

// hold prepares every database and keeps all others from changing it, then
// compares the files a last time.
func (s *settlement) hold(ctx context.Context, plan *settlementPlan) error {
	if len(plan.roots) > 0 {
		if err := s.session.prepareRoots(ctx, plan); err != nil {
			return err
		}
	}
	if err := s.current(ctx); err != nil {
		return err
	}
	if plan.held == nil {
		return ctx.Err()
	}
	operations := make(map[string]string, len(plan.roots))
	for _, r := range plan.roots {
		operations[r.prepared.Summary.RootID] = r.outcome.OperationID
	}
	images, err := plan.held.Seal(ctx, operations)
	if err != nil {
		return err
	}
	for i := range plan.roots {
		r := &plan.roots[i]
		at := slices.IndexFunc(images, func(image shell.PreparedImage) bool { return image.RootID == r.prepared.Summary.RootID })
		if at < 0 {
			return fmt.Errorf("database %s has no prepared image", r.name)
		}
		r.image, r.outcome.Outcome = images[at], DatabaseDecided
	}
	return ctx.Err()
}

func (s *settlement) record(plan *settlementPlan) SettlementRecord {
	record := SettlementRecord{
		ExecutionID: s.id, Scope: s.scope, Call: s.call,
		Outcome: DatabaseDecided, DiscardedStatements: s.discardedStatements(),
	}
	for _, r := range plan.roots {
		record.Roots = append(record.Roots, RecordedRoot{DatabaseRootOutcome: r.outcome, Image: r.image})
	}
	return record
}

func (s *settlement) carryOut(ctx context.Context, plan *settlementPlan, record SettlementRecord) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	work := settlementWork{store: s.store, documents: s.overlay.Store(), overlay: s.overlay}
	if plan.held != nil {
		work.place = plan.held.Place
	}
	err := work.finish(ctx, &record, newSettlementSteps(plan.files))
	s.overlay.ClearOverlay()
	plan.release(ctx)
	if err != nil && record.Outcome != DatabaseDecided {
		// Every change has its end. The next finish closes the record.
		slog.WarnContext(ctx, "the record of a finished Python change could not be closed", "execution_id", record.ExecutionID, "error", err)
		err = nil
	}
	databases := record.Databases()
	if s.session != nil && databases != nil {
		s.session.deliverReviews(ctx, databases)
	}
	return databases, record.Files, err
}

// deliverReviews hands the edits that the saved rows ask for to their review.
// What cannot be handed over stays in the database for its next writer.
func (s *workspaceSession) deliverReviews(ctx context.Context, databases *DatabaseSettlement) {
	for i := range databases.RootOutcomes {
		root := &databases.RootOutcomes[i]
		if root.Outcome != DatabasePublished || s.access.Previews[root.Root] == nil {
			continue
		}
		// Opening a database to write delivers what is waiting in it.
		if _, err := shell.Run(context.WithoutCancel(ctx), shell.Invocation{
			Args: []string{s.access.Roots[root.Root]}, Broker: s.access.Broker, Budget: s.access.Budget,
			Origin: s.access.Origin, Previews: s.access.Previews[root.Root],
		}); err != nil {
			root.Reason = string(shell.Kind(err))
		}
	}
}

// refuse answers for a settlement that changed nothing. What was approved for
// it stays approved for the next attempt.
func (s *settlement) refuse(ctx context.Context, plan *settlementPlan, err error) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	if s.session != nil && s.session.access.RestoreApprovals != nil {
		s.session.access.RestoreApprovals(ctx)
	}
	var conflict *pythondocuments.RevisionConflictError
	var refused *toolrejection.ChangeRefused
	reason := string(shell.Kind(err))
	if errors.As(err, &conflict) {
		s.overlay.RecordPreflightConflict(conflict.Conflict)
		reason = FileConflictReason
	} else if errors.As(err, &refused) {
		reason = FileChangeRefusedReason
	}
	report := s.overlay.Discard()
	report.PartialFailure, report.PartialFailureError = err, err.Error()
	if conflict != nil {
		report.Conflicts = append(report.Conflicts, conflict.Conflict)
	}
	if len(plan.roots) == 0 {
		return nil, report, err
	}
	databases := &DatabaseSettlement{
		Outcome: DatabaseRefused, ExecutionID: s.id, Reason: reason, DiscardedStatements: s.discardedStatements(),
	}
	for _, r := range plan.roots {
		if r.outcome.Outcome == DatabaseRefused {
			databases.RootOutcomes = append(databases.RootOutcomes, r.outcome)
			databases.Code, databases.Reason, databases.Objects = r.outcome.Code, r.outcome.Reason, r.outcome.Objects
		}
	}
	databases.Roots = len(databases.RootOutcomes)
	return databases, report, err
}

// discard drops what a program staged that did not finish cleanly.
func (s *settlement) discard() (*DatabaseSettlement, *pythonruntime.SettlementReport) {
	report := s.overlay.Discard()
	if s.session == nil {
		return nil, report
	}
	changed := s.session.changedRootCount()
	if changed == 0 && s.session.discardedWrites == 0 {
		return nil, report
	}
	return &DatabaseSettlement{
		Outcome: DatabaseDiscarded, ExecutionID: s.id, Roots: changed, DiscardedStatements: s.session.discardedWrites,
	}, report
}

func (s *workspaceSession) changedRoots() ([]stagedRoot, error) {
	var out []stagedRoot
	for _, name := range s.access.Order {
		st := s.stages[s.access.Roots[name]]
		if st == nil {
			continue
		}
		changes, err := st.Changes()
		if err != nil {
			return nil, err
		}
		if !changes.Empty() {
			out = append(out, stagedRoot{name: name, stage: st})
		}
	}
	return out, nil
}

// changedRootCount counts a database whose changes cannot be read as changed.
func (s *workspaceSession) changedRootCount() int {
	n := 0
	for _, st := range s.stages {
		if changes, err := st.Changes(); err != nil || !changes.Empty() {
			n++
		}
	}
	return n
}

// askRoots describes the change to every database and then asks for each. A
// database whose staged rows equal its saved ones leaves the plan.
func (s *workspaceSession) askRoots(ctx context.Context, execution string, plan *settlementPlan, shown []api.ApprovalFileChange) error {
	files, changes := stagedFileEffects(plan.files), reviewFileChanges(shown)
	bases, digests := map[string]int64{}, map[string]string{}
	changed := plan.roots[:0]
	for _, r := range plan.roots {
		r.outcome = DatabaseRootOutcome{Root: r.name, OperationID: rootOperationID(execution, r.name, len(plan.roots))}
		r.request = shell.PublishStagedRequest{
			Invocation: shell.Invocation{
				Args: []string{s.access.Roots[r.name]}, Broker: s.access.Broker, Budget: s.access.Budget, OperationID: r.outcome.OperationID,
				AdmitWrite: s.admitWrite(r.name),
			},
			Stage: r.stage, FileEffects: files, FileChanges: changes, Screen: s.access.Screen, ScreenKey: s.access.ScreenKey,
		}
		summary, empty, err := shell.InspectStagedSummary(ctx, r.request)
		if err != nil {
			r.fail(summary, err)
			plan.roots = append(changed, r)
			return err
		}
		if !empty {
			bases[summary.RootID], digests[summary.RootID] = summary.BaseGeneration, summary.Digest
			changed = append(changed, r)
		}
	}
	clear(plan.roots[len(changed):])
	plan.roots = changed
	for i := range plan.roots {
		r := &plan.roots[i]
		r.request.InvocationBases, r.request.InvocationRootDigests = bases, digests
		prepared, err := shell.PreflightStaged(ctx, r.request)
		if err != nil {
			var summary shell.StagedChangeSummary
			if prepared != nil {
				summary = prepared.Summary
			}
			r.fail(summary, err)
			return err
		}
		r.prepared = prepared
	}
	return nil
}

func (s *workspaceSession) admitWrite(name string) func(context.Context, shell.Write) error {
	if s.access.AdmitWrite == nil {
		return nil
	}
	return func(ctx context.Context, w shell.Write) error { return s.access.AdmitWrite(ctx, name, w) }
}

// prepareRoots takes the writer of every database and imports the changes into
// prepared images, where they can still fail without changing anything.
func (s *workspaceSession) prepareRoots(ctx context.Context, plan *settlementPlan) error {
	holder, ok := s.access.Broker.(shell.Holder)
	if !ok {
		return errWorkspace
	}
	stages := make([]shell.Staging, len(plan.roots))
	for i, r := range plan.roots {
		stages[i] = r.stage
	}
	held, err := holder.Hold(ctx, stages)
	if err != nil {
		return err
	}
	plan.held = held
	for i := range plan.roots {
		r := &plan.roots[i]
		r.request.Invocation.Broker = held
		result, summary, err := shell.CommitStaged(ctx, r.request, r.prepared)
		if err != nil {
			r.fail(summary, err)
			return err
		}
		if len(result.Commits) == 0 {
			return fmt.Errorf("database %s committed nothing", r.name)
		}
		generation := result.Commits[len(result.Commits)-1].Generation
		r.outcome.describe(summary)
		r.outcome.Generation, r.outcome.RestoreGeneration, r.outcome.RestoreAvailable = generation, generation, summary.Destructive
	}
	return nil
}

func (s *workspaceSession) closeStages() {
	for operand, st := range s.stages {
		_ = st.Close()
		delete(s.stages, operand)
	}
	if s.access.Close != nil {
		s.access.Close()
	}
}

func (o *DatabaseRootOutcome) describe(summary shell.StagedChangeSummary) {
	o.PriorGeneration, o.Objects, o.Destructive, o.Digest = summary.BaseGeneration, summary.AllObjects(), summary.Destructive, summary.Digest
}

func (r *stagedRoot) fail(summary shell.StagedChangeSummary, err error) {
	r.outcome.describe(summary)
	kind := shell.Kind(err)
	if kind == shell.Uncertain {
		// A failed write reached a prepared image at most, never the database.
		kind = shell.Execution
	}
	r.outcome.Outcome, r.outcome.Code, r.outcome.Reason = DatabaseRefused, policycode.CommandDatabaseStopped, string(kind)
	r.outcome.ReviewPending = errors.Is(err, shell.ErrReviewPending)
	var shape *shell.UnsupportedShapeError
	var conflict *shell.ConflictError
	if errors.As(err, &shape) {
		r.outcome.Code, r.outcome.Reason, r.outcome.Objects = policycode.CommandDatabaseShapeUnsupported, string(shape.Reason), []string{shape.Object}
	} else if errors.As(err, &conflict) {
		r.outcome.Reason = conflict.Reason
		if len(conflict.Objects) > 0 {
			r.outcome.Objects = slices.Clone(conflict.Objects)
		}
	}
}

func stagedFileEffects(changes []pythondocuments.StagedFileMutation) []shell.StagedFileEffect {
	out := make([]shell.StagedFileEffect, 0, len(changes))
	for _, m := range changes {
		// The times themselves stay out: a repeated run may set the current time,
		// and one approval must still cover it.
		effect := shell.StagedFileEffect{
			Op: m.Operation, RootID: m.Target.RootID, Path: m.Target.RelPath, Content: m.Data,
			ExpectedRevision: expectedRevision(m.BaseRevision),
		}
		if m.Source != nil {
			effect.OldPath = m.Source.RelPath
			if m.SourceBaseRevision != nil {
				effect.ExpectedRevision += "<" + expectedRevision(*m.SourceBaseRevision)
			}
		}
		out = append(out, effect)
	}
	return out
}

func expectedRevision(r pythondocuments.DocumentRevision) string {
	return fmt.Sprintf("%t:%s:%d", r.Absent, r.DiskSHA256, r.Version)
}

func reviewFileChanges(changes []api.ApprovalFileChange) []shell.ReviewFileChange {
	out := make([]shell.ReviewFileChange, len(changes))
	for i, c := range changes {
		out[i] = shell.ReviewFileChange{
			Op: c.Operation, RootID: c.RootID, Path: c.Path, OldPath: c.FromPath, Before: c.Before, After: c.After,
			BeforeSHA256: c.BeforeSHA256, AfterSHA256: c.AfterSHA256, BeforeBytes: c.BeforeBytes, AfterBytes: c.AfterBytes, Note: c.PreviewNote,
		}
	}
	return out
}

func rootOperationID(execution, root string, total int) string {
	if total > 1 {
		return execution + ":" + root
	}
	return execution
}
