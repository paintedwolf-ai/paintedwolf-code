package pythondocuments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// OperationStatus records the durable lifecycle state of a single publication step.
type OperationStatus string

const (
	OperationPending    OperationStatus = "pending"
	OperationNotApplied OperationStatus = "not_applied"
	OperationRejected   OperationStatus = "rejected"
	OperationCommitted  OperationStatus = "committed"
)

// OperationOwner pins which host effect owner owns a publication operation.
type OperationOwner string

const (
	OperationOwnerEditor OperationOwner = "editor"
	OperationOwnerDisk   OperationOwner = "disk"
)

// OperationRecord binds a deterministic OperationID to its pinned effect owner,
// precise mutation inputs, and durable outcome.
type OperationRecord struct {
	OperationID string          `json:"operation_id"`
	Owner       OperationOwner  `json:"owner,omitempty"`
	DocumentID  string          `json:"document_id,omitempty"`
	Operation   string          `json:"operation,omitempty"`
	Target      string          `json:"target,omitempty"`
	InputDigest string          `json:"input_digest,omitempty"`
	Status      OperationStatus `json:"status"`
	Result      PublishResult   `json:"result,omitempty"`
}

// OperationMismatchError is returned when a replay presents an OperationID
// whose operation, target, or normalized inputs do not match the durable record.
type OperationMismatchError struct {
	OperationID string
	Detail      string
}

func (e *OperationMismatchError) Error() string {
	return fmt.Sprintf("operation %q replay mismatch: %s", e.OperationID, e.Detail)
}

// VerifyMatch ensures r matches want's operation, target, and normalized input digest.
func (r OperationRecord) VerifyMatch(want OperationRecord) error {
	if r.Operation != "" && want.Operation != "" && r.Operation != want.Operation {
		return &OperationMismatchError{OperationID: r.OperationID, Detail: fmt.Sprintf("operation %q != %q", r.Operation, want.Operation)}
	}
	if r.Target != "" && want.Target != "" && r.Target != want.Target {
		return &OperationMismatchError{OperationID: r.OperationID, Detail: fmt.Sprintf("target %q != %q", r.Target, want.Target)}
	}
	if r.InputDigest != "" && want.InputDigest != "" && r.InputDigest != want.InputDigest {
		return &OperationMismatchError{OperationID: r.OperationID, Detail: "normalized input digest mismatch"}
	}
	return nil
}

func marshalCanonicalJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("marshal canonical operation key: %v", err))
	}
	return raw
}

// CanonicalTargetKey returns an unambiguous JSON key including namespace, root,
// branch, document ID, and relative path.
func CanonicalTargetKey(t pythonruntime.CanonicalTarget) string {
	raw := marshalCanonicalJSON(struct {
		NS     string `json:"ns"`
		Root   string `json:"root"`
		Branch string `json:"branch,omitempty"`
		Doc    string `json:"doc,omitempty"`
		Path   string `json:"path"`
	}{
		NS:     string(t.Namespace),
		Root:   t.RootID,
		Branch: t.Branch,
		Doc:    t.DocumentID,
		Path:   cleanRelPath(t.RelPath),
	})
	return string(raw)
}

// OperationIdentity derives an unambiguous typed OperationID from the
// invocation, operation kind, canonical target (including branch and document
// ID), and optional move source.
func OperationIdentity(execID, op string, target pythonruntime.CanonicalTarget, source *pythonruntime.CanonicalTarget) string {
	if execID == "" {
		return ""
	}
	var srcKey string
	if source != nil {
		srcKey = CanonicalTargetKey(*source)
	}
	raw := marshalCanonicalJSON(struct {
		Exec   string `json:"exec"`
		Op     string `json:"op"`
		Target string `json:"target"`
		Source string `json:"source,omitempty"`
	}{
		Exec:   execID,
		Op:     op,
		Target: CanonicalTargetKey(target),
		Source: srcKey,
	})
	return "op:" + SHA256Hex(raw)
}

// StepOperationID derives an unambiguous typed child OperationID for one step
// of a compound operation (such as "move_write" or "move_delete") so no legal
// filename can collide with a compound step identity.
func StepOperationID(parentOpID, step string) string {
	if parentOpID == "" {
		return ""
	}
	raw := marshalCanonicalJSON(struct {
		Parent string `json:"parent"`
		Step   string `json:"step"`
	}{
		Parent: parentOpID,
		Step:   step,
	})
	return "step:" + SHA256Hex(raw)
}

// WriteInputDigest returns a canonical SHA-256 digest of a PublishWriteRequest.
func WriteInputDigest(req PublishWriteRequest) string {
	raw := marshalCanonicalJSON(struct {
		Op     string      `json:"op"`
		Target string      `json:"target"`
		Base   string      `json:"base"`
		SHA    string      `json:"sha"`
		Mode   fs.FileMode `json:"mode"`
		Create bool        `json:"create"`
	}{
		Op:     "write",
		Target: CanonicalTargetKey(req.Target),
		Base:   req.BaseRevision.Identity(),
		SHA:    SHA256Hex(req.Bytes),
		Mode:   req.Mode,
		Create: req.Create,
	})
	return SHA256Hex(raw)
}

// DeleteInputDigest returns a canonical SHA-256 digest of a PublishDeleteRequest.
func DeleteInputDigest(req PublishDeleteRequest) string {
	raw := marshalCanonicalJSON(struct {
		Op     string `json:"op"`
		Target string `json:"target"`
		Base   string `json:"base"`
		IsDir  bool   `json:"is_dir"`
	}{
		Op:     "delete",
		Target: CanonicalTargetKey(req.Target),
		Base:   req.BaseRevision.Identity(),
		IsDir:  req.IsDir,
	})
	return SHA256Hex(raw)
}

// MoveInputDigest returns a canonical SHA-256 digest of a PublishMoveRequest.
func MoveInputDigest(req PublishMoveRequest) string {
	raw := marshalCanonicalJSON(struct {
		Op      string      `json:"op"`
		Source  string      `json:"source"`
		SrcBase string      `json:"src_base"`
		Target  string      `json:"target"`
		DstBase string      `json:"dst_base"`
		Mod     bool        `json:"mod"`
		SHA     string      `json:"sha,omitempty"`
		Mode    fs.FileMode `json:"mode"`
	}{
		Op:      "move",
		Source:  CanonicalTargetKey(req.Source),
		SrcBase: req.SourceBaseRevision.Identity(),
		Target:  CanonicalTargetKey(req.Target),
		DstBase: req.TargetBaseRevision.Identity(),
		Mod:     req.HasModifiedBytes,
		SHA:     SHA256Hex(req.Bytes),
		Mode:    req.Mode,
	})
	return SHA256Hex(raw)
}

// MkdirInputDigest returns a canonical SHA-256 digest of a PublishMkdirRequest.
func MkdirInputDigest(req PublishMkdirRequest) string {
	raw := marshalCanonicalJSON(struct {
		Op     string      `json:"op"`
		Target string      `json:"target"`
		Base   string      `json:"base"`
		Mode   fs.FileMode `json:"mode"`
	}{
		Op:     "mkdir",
		Target: CanonicalTargetKey(req.Target),
		Base:   req.BaseRevision.Identity(),
		Mode:   req.Mode,
	})
	return SHA256Hex(raw)
}

// SetTimesInputDigest returns a canonical SHA-256 digest of a
// PublishSetTimesRequest.
func SetTimesInputDigest(req PublishSetTimesRequest) string {
	raw := marshalCanonicalJSON(struct {
		Op     string     `json:"op"`
		Target string     `json:"target"`
		Base   string     `json:"base"`
		Access *time.Time `json:"access,omitempty"`
		Modify *time.Time `json:"modify,omitempty"`
		IsDir  bool       `json:"is_dir"`
	}{
		Op:     opSetTimes,
		Target: CanonicalTargetKey(req.Target),
		Base:   req.BaseRevision.Identity(),
		Access: req.Access,
		Modify: req.Modify,
		IsDir:  req.IsDir,
	})
	return SHA256Hex(raw)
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
	AccessTime         *time.Time                     `json:"access_time,omitempty"`
	ModifyTime         *time.Time                     `json:"modify_time,omitempty"`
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
			BaseRevision:      a.pins.pinnedBase(m.target),
			Data:              append([]byte(nil), m.data...),
			HasModifiedBytes:  m.hasModifiedBytes,
			Mode:              m.mode,
			IsDir:             m.isDir,
			AccessTime:        m.accessTime,
			ModifyTime:        m.modifyTime,
			ParentOperationID: m.parentOpID,
			WriteOriginFrame:  m.writeOriginFrame,
			FlushCloseFrame:   m.flushCloseFrame,
		}
		if m.source != nil {
			src := *m.source
			srcBase := a.pins.pinnedBase(src)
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
	changed := make(map[CanonicalKey]bool, len(mutations))
	for _, m := range mutations {
		key := a.pins.keyOf(m.Target)
		if _, pinned := a.pins.Get(m.Target); pinned {
			// Only a step that changes nothing but times depends on the held times.
			held := m.Operation == opSetTimes && !changed[key]
			if err := checkTargetRevision(ctx, a.store, m.Target, m.BaseRevision, held); err != nil {
				return err
			}
		}
		changed[key] = true
		if m.Source != nil && m.SourceBaseRevision != nil {
			if _, pinned := a.pins.Get(*m.Source); pinned {
				if err := checkTargetRevision(ctx, a.store, *m.Source, *m.SourceBaseRevision, false); err != nil {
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
	}, a.pins.pinnedBase(conflict.Target), nil, 0, &c, false)
}

// PublishStagedMutation publishes one durable mutation through store, never
// overwriting a destination whose revision changed. It returns the committed
// revision, which the next step for the same target must expect. The step is
// recorded in overlay's document evidence when overlay is present.
func PublishStagedMutation(ctx context.Context, store DocumentStore, overlay *OverlayAdapter, m StagedFileMutation) (*pythonruntime.SettlementReport, DocumentRevision, error) {
	report := &pythonruntime.SettlementReport{CleanCompletion: true}
	if store == nil {
		return report, DocumentRevision{}, nil
	}
	record := func(op string, committed *DocumentRevision, written int64, conflict *pythonruntime.RevisionConflict, partial bool) {
		if overlay == nil {
			return
		}
		step := survivingMutation{
			op:               op,
			target:           m.Target,
			data:             m.Data,
			hasModifiedBytes: m.HasModifiedBytes,
			mode:             m.Mode,
			isDir:            m.IsDir,
			parentOpID:       m.ParentOperationID,
			writeOriginFrame: m.WriteOriginFrame,
			flushCloseFrame:  m.FlushCloseFrame,
		}
		if op == m.Operation {
			step.source = m.Source
		}
		overlay.recordPublication(m.ParentOperationID, step, m.BaseRevision, committed, written, conflict, partial)
	}
	res, err := publishMutation(ctx, store, m)
	committed := res.CommittedRevision
	if err != nil {
		landed := committed.HasIdentity()
		if landed {
			op := landedOperation(m.Operation, m.BaseRevision)
			report.Published = append(report.Published, pythonruntime.PublishedChange{
				Target:            m.Target,
				Operation:         op,
				BaseRevision:      m.BaseRevision.Identity(),
				CommittedRevision: committed.Identity(),
				BytesWritten:      res.BytesWritten,
			})
			record(op, &committed, res.BytesWritten, nil, true)
		}
		conflict := res.Conflict
		var conflictErr *RevisionConflictError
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
		record(m.Operation, nil, 0, conflict, landed)
		return report, committed, err
	}
	record(m.Operation, &committed, res.BytesWritten, nil, false)
	report.Published = append(report.Published, pythonruntime.PublishedChange{
		Target:            m.Target,
		Operation:         m.Operation,
		PreviousTarget:    m.Source,
		BaseRevision:      m.BaseRevision.Identity(),
		CommittedRevision: committed.Identity(),
		BytesWritten:      res.BytesWritten,
	})
	return report, committed, nil
}

func checkTargetRevision(ctx context.Context, store DocumentStore, target pythonruntime.CanonicalTarget, base DocumentRevision, heldMetadata bool) error {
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
	expected, found := base.Identity(), actual.Identity()
	matches := base.Matches(actual)
	if matches && heldMetadata && base.HasModTime && actual.HasModTime &&
		(base.ModTimeUnixNano != actual.ModTimeUnixNano || base.BackingIdentity != actual.BackingIdentity) {
		matches = false
		expected += fmt.Sprintf("|id=%s|mtime=%d", base.BackingIdentity, base.ModTimeUnixNano)
		found += fmt.Sprintf("|id=%s|mtime=%d", actual.BackingIdentity, actual.ModTimeUnixNano)
	}
	if !matches {
		return &RevisionConflictError{
			Conflict: pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: expected,
				ActualRevision:   found,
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

func publishMutation(ctx context.Context, store DocumentStore, m StagedFileMutation) (PublishResult, error) {
	switch m.Operation {
	case pythonruntime.WorkspaceCreate, pythonruntime.WorkspaceWrite:
		return store.PublishWrite(ctx, PublishWriteRequest{
			OperationID:  m.OperationID,
			Target:       m.Target,
			BaseRevision: m.BaseRevision,
			Bytes:        m.Data,
			Mode:         m.Mode,
			Create:       m.Operation == pythonruntime.WorkspaceCreate,
		})
	case pythonruntime.WorkspaceDelete:
		return store.PublishDelete(ctx, PublishDeleteRequest{
			OperationID:  m.OperationID,
			Target:       m.Target,
			BaseRevision: m.BaseRevision,
			IsDir:        m.IsDir,
		})
	case pythonruntime.WorkspaceMove:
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
	case pythonruntime.WorkspaceMkdir:
		return store.PublishMkdir(ctx, PublishMkdirRequest{
			OperationID:  m.OperationID,
			Target:       m.Target,
			BaseRevision: m.BaseRevision,
			Mode:         m.Mode,
		})
	case opSetTimes:
		return store.PublishSetTimes(ctx, PublishSetTimesRequest{
			OperationID:  m.OperationID,
			Target:       m.Target,
			BaseRevision: m.BaseRevision,
			Access:       m.AccessTime,
			Modify:       m.ModifyTime,
			IsDir:        m.IsDir,
		})
	default:
		return PublishResult{}, errors.New("unsupported outbox mutation operation: " + m.Operation)
	}
}
