package pythondocuments

import (
	"context"
	"errors"
	"io/fs"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// OperationStatus records whether an operation is in-flight or durably committed.
type OperationStatus string

const (
	OperationPending   OperationStatus = "pending"
	OperationCommitted OperationStatus = "committed"
)

// OperationRecord binds a deterministic OperationID to a precise mutation step
// and its durable outcome.
type OperationRecord struct {
	OperationID string          `json:"operation_id"`
	Operation   string          `json:"operation,omitempty"`
	Target      string          `json:"target,omitempty"`
	Status      OperationStatus `json:"status"`
	Result      PublishResult   `json:"result,omitempty"`
}

// OperationOutcome classifies what an effect owner can establish from its own
// durable evidence when reconciling an in-flight OperationPending record.
type OperationOutcome string

const (
	OperationOutcomeUnknown    OperationOutcome = "unknown"
	OperationOutcomeNotApplied OperationOutcome = "not_applied"
	OperationOutcomeCommitted  OperationOutcome = "committed"
)

// OperationResolution is the effect owner's authoritative answer for an
// in-flight OperationID after a crash or failed ledger persistence.
type OperationResolution struct {
	Outcome OperationOutcome
	Result  PublishResult
}

// OperationResolver is optionally implemented by effect owners that retain
// durable per-operation evidence and can establish whether an in-flight
// operation committed without guessing from file bytes.
type OperationResolver interface {
	ResolveOperation(ctx context.Context, opID string) (OperationResolution, error)
}

// OperationAwareDoor is implemented by MutationDoors that consume OperationID
// directly (including distinct steps of compound operations such as modified
// moves) using the shared durable OperationLedger.
type OperationAwareDoor interface {
	SetOperationLedger(ledger OperationLedger)
}

// OperationOutcomeUnresolvedError is returned when an operation was recorded
// as in-flight before an interruption and the effect owner cannot durably
// establish whether the mutation committed. Callers preserve unresolved state
// rather than repeating the mutation or guessing from file contents.
type OperationOutcomeUnresolvedError struct {
	OperationID string
}

func (e *OperationOutcomeUnresolvedError) Error() string {
	return "operation outcome unresolved after interruption: " + e.OperationID
}

// OperationLedger persists 2-phase per-operation intent and committed results
// so retries after a crash between document mutation and receipt save recover
// without duplicating writes or discarding external changes.
type OperationLedger interface {
	LoadOperation(opID string) (OperationRecord, bool, error)
	SaveOperation(rec OperationRecord) error
}

// StagedFileMutation is a durable, serializable representation of one
// surviving file-overlay mutation for outbox persistence and restart replay.
type StagedFileMutation struct {
	OperationID        string                         `json:"operation_id,omitempty"`
	Operation          string                         `json:"operation"`
	Target             pythonruntime.CanonicalTarget  `json:"target"`
	BaseRevision       DocumentRevision               `json:"base_revision"`
	Source             *pythonruntime.CanonicalTarget `json:"source,omitempty"`
	SourceBaseRevision *DocumentRevision              `json:"source_base_revision,omitempty"`
	Data               []byte                         `json:"data,omitempty"`
	HasModifiedBytes   bool                           `json:"has_modified_bytes,omitempty"`
	Mode               fs.FileMode                    `json:"mode,omitempty"`
	IsDir              bool                           `json:"is_dir,omitempty"`
	ParentOperationID  string                         `json:"parent_operation_id,omitempty"`
	WriteOriginFrame   *pythonruntime.DeclaredFrame   `json:"write_origin_frame,omitempty"`
	FlushCloseFrame    *pythonruntime.DeclaredFrame   `json:"flush_close_frame,omitempty"`
}

// SnapshotMutations returns the surviving net overlay mutations with their
// pinned base revisions without modifying or clearing the overlay.
func (a *OverlayAdapter) SnapshotMutations() []StagedFileMutation {
	a.mu.Lock()
	mutations := a.collectSurvivingMutationsLocked()
	a.mu.Unlock()
	if len(mutations) == 0 {
		return nil
	}
	out := make([]StagedFileMutation, 0, len(mutations))
	for _, m := range mutations {
		item := StagedFileMutation{
			Operation:         m.op,
			Target:            m.target,
			BaseRevision:      a.pinnedBase(m.target),
			Data:              append([]byte(nil), m.data...),
			HasModifiedBytes:  m.hasModifiedBytes,
			Mode:              m.mode,
			IsDir:             m.isDir,
			ParentOperationID: m.parentOpID,
			WriteOriginFrame:  m.writeOriginFrame,
			FlushCloseFrame:   m.flushCloseFrame,
		}
		if m.source != nil {
			src := *m.source
			srcBase := a.pinnedBase(src)
			item.Source = &src
			item.SourceBaseRevision = &srcBase
		}
		out = append(out, item)
	}
	return out
}

// Preflight checks every pinned surviving overlay mutation against the current
// host document store revisions without publishing or clearing the overlay.
func (a *OverlayAdapter) Preflight(ctx context.Context) error {
	if a.store == nil {
		return nil
	}
	mutations := a.SnapshotMutations()
	for _, m := range mutations {
		if _, pinned := a.pins.Get(m.Target); pinned {
			if err := checkTargetRevision(ctx, a.store, m.Target, m.BaseRevision); err != nil {
				return err
			}
		}
		if m.Source != nil && m.SourceBaseRevision != nil {
			if _, pinned := a.pins.Get(*m.Source); pinned {
				if err := checkTargetRevision(ctx, a.store, *m.Source, *m.SourceBaseRevision); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// RecordPreflightConflict records a preflight revision conflict in the
// adapter's document evidence log so receipts reflect the conflict.
func (a *OverlayAdapter) RecordPreflightConflict(conflict pythonruntime.RevisionConflict) {
	c := conflict
	a.recordPublication("", survivingMutation{
		op:     "write",
		target: conflict.Target,
	}, a.pinnedBase(conflict.Target), nil, 0, &c, false)
}

// PublishSingleMutation publishes one surviving overlay mutation through the
// adapter's store and records the corresponding DocumentEvidence entry.
func (a *OverlayAdapter) PublishSingleMutation(ctx context.Context, m StagedFileMutation) (*pythonruntime.SettlementReport, error) {
	report := &pythonruntime.SettlementReport{CleanCompletion: true}
	if a.store == nil {
		return report, nil
	}
	sm := survivingMutation{
		op:               m.Operation,
		target:           m.Target,
		source:           m.Source,
		data:             m.Data,
		hasModifiedBytes: m.HasModifiedBytes,
		mode:             m.Mode,
		isDir:            m.IsDir,
		parentOpID:       m.ParentOperationID,
		writeOriginFrame: m.WriteOriginFrame,
		flushCloseFrame:  m.FlushCloseFrame,
	}
	res, err := publishMutation(ctx, a.store, m)
	if err != nil {
		var conflictErr *RevisionConflictError
		if errors.As(err, &conflictErr) {
			c := conflictErr.Conflict
			report.CleanCompletion = false
			report.Conflicts = append(report.Conflicts, c)
			report.PartialFailure = err
			report.PartialFailureError = err.Error()
			a.recordPublication(m.ParentOperationID, sm, m.BaseRevision, nil, 0, &c, false)
			return report, err
		}
		report.CleanCompletion = false
		report.PartialFailure = err
		report.PartialFailureError = err.Error()
		var committed *DocumentRevision
		if res.CommittedRevision.Identity() != "" {
			cr := res.CommittedRevision
			committed = &cr
			report.Published = append(report.Published, pythonruntime.PublishedChange{
				Target:            m.Target,
				Operation:         m.Operation,
				PreviousTarget:    m.Source,
				BaseRevision:      m.BaseRevision.Identity(),
				CommittedRevision: res.CommittedRevision.Identity(),
				BytesWritten:      res.BytesWritten,
			})
		}
		a.recordPublication(m.ParentOperationID, sm, m.BaseRevision, committed, res.BytesWritten, nil, true)
		return report, err
	}
	cr := res.CommittedRevision
	a.recordPublication(m.ParentOperationID, sm, m.BaseRevision, &cr, res.BytesWritten, nil, false)
	report.Published = append(report.Published, pythonruntime.PublishedChange{
		Target:            m.Target,
		Operation:         m.Operation,
		PreviousTarget:    m.Source,
		BaseRevision:      m.BaseRevision.Identity(),
		CommittedRevision: res.CommittedRevision.Identity(),
		BytesWritten:      res.BytesWritten,
	})
	return report, nil
}

func checkTargetRevision(ctx context.Context, store DocumentStore, target pythonruntime.CanonicalTarget, base DocumentRevision) error {
	snap, errno := store.StatDocument(ctx, target)
	var actual DocumentRevision
	switch errno {
	case 0:
		actual = snap.Revision
	case pythonruntime.ErrnoENOENT:
		actual = absentDocumentRevision(target)
	default:
		return errors.New("preflight stat failed")
	}
	if !base.Matches(actual) {
		return &RevisionConflictError{
			Conflict: pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   actual.Identity(),
			},
		}
	}
	return nil
}

// ClearOverlay discards staged overlay entries after they have been published
// or explicitly aborted.
func (a *OverlayAdapter) ClearOverlay() {
	a.mu.Lock()
	clear(a.overlay)
	a.mu.Unlock()
}

// Store returns the underlying DocumentStore for outbox replay.
func (a *OverlayAdapter) Store() DocumentStore { return a.store }

// PublishMutations publishes a durable outbox mutation list through store,
// never overwriting a destination whose revision changed since preflight.
func PublishMutations(ctx context.Context, store DocumentStore, mutations []StagedFileMutation) (*pythonruntime.SettlementReport, error) {
	report := &pythonruntime.SettlementReport{CleanCompletion: true}
	if store == nil || len(mutations) == 0 {
		return report, nil
	}
	for _, m := range mutations {
		res, err := publishMutation(ctx, store, m)
		if err != nil {
			var conflictErr *RevisionConflictError
			conflict := res.Conflict
			if conflict == nil && errors.As(err, &conflictErr) {
				c := conflictErr.Conflict
				conflict = &c
			}
			if conflict != nil {
				report.Conflicts = append(report.Conflicts, *conflict)
			}
			report.CleanCompletion = false
			report.PartialFailure = err
			report.PartialFailureError = err.Error()
			return report, err
		}
		report.Published = append(report.Published, pythonruntime.PublishedChange{
			Target:            m.Target,
			Operation:         m.Operation,
			PreviousTarget:    m.Source,
			BaseRevision:      m.BaseRevision.Identity(),
			CommittedRevision: res.CommittedRevision.Identity(),
			BytesWritten:      res.BytesWritten,
		})
	}
	return report, nil
}

func publishMutation(ctx context.Context, store DocumentStore, m StagedFileMutation) (PublishResult, error) {
	switch m.Operation {
	case "create", "write":
		return store.PublishWrite(ctx, PublishWriteRequest{
			OperationID:  m.OperationID,
			Target:       m.Target,
			BaseRevision: m.BaseRevision,
			Bytes:        m.Data,
			Mode:         m.Mode,
			Create:       m.Operation == "create",
		})
	case "delete":
		return store.PublishDelete(ctx, PublishDeleteRequest{
			OperationID:  m.OperationID,
			Target:       m.Target,
			BaseRevision: m.BaseRevision,
			IsDir:        m.IsDir,
		})
	case "move":
		if m.Source == nil || m.SourceBaseRevision == nil {
			return PublishResult{}, errors.New("missing move source in outbox mutation")
		}
		return store.PublishMove(ctx, PublishMoveRequest{
			OperationID:        m.OperationID,
			Source:             *m.Source,
			SourceBaseRevision: *m.SourceBaseRevision,
			Target:             m.Target,
			TargetBaseRevision: m.BaseRevision,
			HasModifiedBytes:   m.HasModifiedBytes,
			Bytes:              m.Data,
			Mode:               m.Mode,
		})
	case "mkdir":
		return store.PublishMkdir(ctx, PublishMkdirRequest{
			OperationID:  m.OperationID,
			Target:       m.Target,
			BaseRevision: m.BaseRevision,
			Mode:         m.Mode,
		})
	default:
		return PublishResult{}, errors.New("unsupported outbox mutation operation: " + m.Operation)
	}
}
