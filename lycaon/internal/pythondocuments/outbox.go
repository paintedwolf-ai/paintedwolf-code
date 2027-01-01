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

// OperationStatus is how far one publication step got.
type OperationStatus string

const (
	OperationPending    OperationStatus = "pending"
	OperationNotApplied OperationStatus = "not_applied"
	OperationRejected   OperationStatus = "rejected"
	OperationCommitted  OperationStatus = "committed"
)

// OperationOwner is who holds the text a step changes.
type OperationOwner string

const (
	OperationOwnerEditor OperationOwner = "editor"
	OperationOwnerDisk   OperationOwner = "disk"
)

// OperationRecord is one publication step: what it changes, who holds the text
// it changes, and its result.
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

// CanonicalTargetKey is JSON, so no path can look like another target.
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

// OperationIdentity derives a step's ID from the execution and what the step
// changes, so a repeat of the same execution has the same IDs.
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

// StepOperationID derives the ID of one part of a move that writes new content.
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

func writeInputDigest(req PublishWriteRequest) string {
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

func deleteInputDigest(req PublishDeleteRequest) string {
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

func moveInputDigest(req PublishMoveRequest) string {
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

func mkdirInputDigest(req PublishMkdirRequest) string {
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

func setTimesInputDigest(req PublishSetTimesRequest) string {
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

// OperationOutcomeUnresolvedError reports a step that began and whose result is
// not known. The step stays pending: in the editor case, equal file content
// does not prove who wrote it (disk writes verify landing separately).
type OperationOutcomeUnresolvedError struct {
	OperationID string
}

func (e *OperationOutcomeUnresolvedError) Error() string {
	return "operation outcome unresolved after interruption: " + e.OperationID
}

// OperationLedger keeps the record of each publication step across restarts:
// first that it begins, then its result.
type OperationLedger interface {
	LoadOperation(ctx context.Context, opID string) (OperationRecord, bool, error)
	SaveOperation(ctx context.Context, rec OperationRecord) error
}

// StagedFileMutation is one file change of a program, as saved until it is made.
type StagedFileMutation struct {
	OperationID        string                         `json:"operation_id,omitempty"`
	Operation          string                         `json:"operation"`
	Target             pythonruntime.CanonicalTarget  `json:"target"`
	TargetKey          string                         `json:"target_key,omitempty"`
	ParentKey          string                         `json:"parent_key,omitempty"`
	BaseRevision       DocumentRevision               `json:"base_revision"`
	Source             *pythonruntime.CanonicalTarget `json:"source,omitempty"`
	SourceKey          string                         `json:"source_key,omitempty"`
	SourceParentKey    string                         `json:"source_parent_key,omitempty"`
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
	// Unrecoverable says that a person accepted the loss of what the change
	// replaces or removes.
	Unrecoverable       bool     `json:"unrecoverable,omitempty"`
	OriginExternal      bool     `json:"origin_external,omitempty"`
	OriginURLs          []string `json:"origin_urls,omitempty"`
	HasOriginURLs       bool     `json:"has_origin_urls,omitempty"`
	PreservedOriginPath string   `json:"preserved_origin_path,omitempty"`
}

// SnapshotMutations returns the program's net file changes, each with the
// revision it was based on.
func (a *OverlayAdapter) SnapshotMutations(ctx context.Context) ([]StagedFileMutation, error) {
	a.mu.Lock()
	mutations, err := a.planSettlementLocked(ctx)
	a.mu.Unlock()
	if err != nil || len(mutations) == 0 {
		return nil, err
	}
	out := make([]StagedFileMutation, 0, len(mutations))
	for _, m := range mutations {
		var baseRev DocumentRevision
		switch {
		case m.replaces != nil && m.replaces.host != nil:
			baseRev, _ = a.pins.pinnedBase(*m.replaces.host)
		case m.entry != nil && m.entry.host != nil && m.op != pythonruntime.WorkspaceMove:
			baseRev, _ = a.pins.pinnedBase(*m.entry.host)
		default:
			// Nothing stands there when its turn comes, also when the pin still
			// holds what an earlier step moves away.
			var ok bool
			if baseRev, ok = a.pins.pinnedBase(m.target); !ok || !baseRev.Absent {
				baseRev = absentDocumentRevision(m.target)
			}
		}
		item := StagedFileMutation{
			Operation:           m.op,
			Target:              m.target,
			TargetKey:           canonicalKeyString(a.pins.keyOf(m.target)),
			ParentKey:           canonicalKeyString(a.pins.keyOf(parentTarget(m.target))),
			BaseRevision:        baseRev,
			Data:                append([]byte(nil), m.data...),
			HasModifiedBytes:    m.hasModifiedBytes,
			Mode:                m.mode,
			IsDir:               m.isDir,
			AccessTime:          m.accessTime,
			ModifyTime:          m.modifyTime,
			ParentOperationID:   m.parentOpID,
			WriteOriginFrame:    m.writeOriginFrame,
			FlushCloseFrame:     m.flushCloseFrame,
			OriginExternal:      m.origin.Held,
			OriginURLs:          m.origin.URLs,
			HasOriginURLs:       m.originTracked,
			PreservedOriginPath: m.preservedOriginPath,
		}
		if m.source != nil {
			src := *m.source
			item.Source = &src
			item.SourceKey = canonicalKeyString(a.pins.keyOf(src))
			item.SourceParentKey = canonicalKeyString(a.pins.keyOf(parentTarget(src)))
			if m.entry != nil && m.entry.host != nil {
				if srcBase, ok := a.pins.pinnedBase(*m.entry.host); ok {
					item.SourceBaseRevision = &srcBase
				}
			} else if srcBase, ok := a.pins.pinnedBase(src); ok {
				item.SourceBaseRevision = &srcBase
			}
		}
		out = append(out, item)
	}
	return out, nil
}

// Preflight refuses the changes when a file they are based on has changed.
// Nothing has been moved yet, so it looks at each file where the program found it.
func (a *OverlayAdapter) Preflight(ctx context.Context) error {
	if a.store == nil {
		return nil
	}
	a.mu.Lock()
	mutations, err := a.planSettlementLocked(ctx)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	checked := make(map[CanonicalKey]bool, len(mutations))
	changed := make(map[CanonicalKey]bool, len(mutations))
	check := func(target pythonruntime.CanonicalTarget, base DocumentRevision, held bool) error {
		key := a.pins.keyOf(target)
		if checked[key] {
			return nil
		}
		checked[key] = true
		return checkTargetRevision(ctx, a.store, target, base, held)
	}
	for _, m := range mutations {
		for _, e := range []*planEntry{m.entry, m.replaces} {
			if e == nil || e.host == nil {
				continue
			}
			base, pinned := a.pins.pinnedBase(*e.host)
			if !pinned {
				return &RevisionConflictError{Conflict: pythonruntime.RevisionConflict{
					Target:           *e.host,
					ExpectedRevision: "unpinned",
					ActualRevision:   "unpinned",
				}}
			}
			// Only a step that changes nothing but times depends on the held times.
			if err := check(*e.host, base, m.op == opSetTimes); err != nil {
				return err
			}
		}
		arrives := m.op != pythonruntime.WorkspaceDelete && m.op != opSetTimes && m.replaces == nil
		base, pinned := a.pins.pinnedBase(m.target)
		if arrives && (pinned || !changed[a.pins.keyOf(m.target)] && !a.insideChanged(m.target, changed)) {
			if !pinned {
				base = absentDocumentRevision(m.target)
			}
			if err := check(m.target, base, false); err != nil {
				return err
			}
		}
		changed[a.pins.keyOf(m.target)] = true
		if m.source != nil {
			changed[a.pins.keyOf(*m.source)] = true
		}
	}
	return nil
}

// insideChanged reports whether an earlier step changed a folder around target.
func (a *OverlayAdapter) insideChanged(target pythonruntime.CanonicalTarget, changed map[CanonicalKey]bool) bool {
	for dir := parentTarget(target); dir.RelPath != ""; dir = parentTarget(dir) {
		if changed[a.pins.keyOf(dir)] {
			return true
		}
	}
	return false
}

// RecordPreflightConflict records a preflight revision conflict in the
// adapter's document evidence log so receipts reflect the conflict.
func (a *OverlayAdapter) RecordPreflightConflict(conflict pythonruntime.RevisionConflict) {
	c := conflict
	baseRev, _ := a.pins.pinnedBase(conflict.Target)
	a.recordPublication("", survivingMutation{
		op:     "write",
		target: conflict.Target,
	}, baseRev, nil, 0, &c, false)
}

// PublishStagedMutation makes one change through store, unless its destination
// has another revision than expected. It returns the committed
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
	snap, errno := store.ReadDocument(withPathUse(ctx, PathReplace), target)
	_ = snap.Text.Close()
	var actual DocumentRevision
	switch errno {
	case 0:
		actual = snap.Revision
	case pythonruntime.ErrnoENOENT:
		actual = absentDocumentRevision(target)
	default:
		return errors.New("preflight read failed")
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
			Unrecoverable:       m.Unrecoverable,
			OperationID:         m.OperationID,
			Target:              m.Target,
			BaseRevision:        m.BaseRevision,
			Bytes:               m.Data,
			Mode:                m.Mode,
			Create:              m.Operation == pythonruntime.WorkspaceCreate,
			OriginExternal:      m.OriginExternal,
			OriginURLs:          m.OriginURLs,
			HasOriginURLs:       m.HasOriginURLs,
			PreservedOriginPath: m.PreservedOriginPath,
		})
	case pythonruntime.WorkspaceDelete:
		return store.PublishDelete(ctx, PublishDeleteRequest{
			Unrecoverable: m.Unrecoverable,
			OperationID:   m.OperationID,
			Target:        m.Target,
			BaseRevision:  m.BaseRevision,
			IsDir:         m.IsDir,
		})
	case pythonruntime.WorkspaceMove:
		if m.Source == nil || m.SourceBaseRevision == nil {
			return PublishResult{}, errors.New("missing move source in outbox mutation")
		}
		return store.PublishMove(ctx, PublishMoveRequest{
			Unrecoverable:       m.Unrecoverable,
			OperationID:         m.OperationID,
			Source:              *m.Source,
			SourceBaseRevision:  *m.SourceBaseRevision,
			Target:              m.Target,
			TargetBaseRevision:  m.BaseRevision,
			HasModifiedBytes:    m.HasModifiedBytes,
			Bytes:               m.Data,
			Mode:                m.Mode,
			OriginExternal:      m.OriginExternal,
			OriginURLs:          m.OriginURLs,
			HasOriginURLs:       m.HasOriginURLs,
			PreservedOriginPath: m.PreservedOriginPath,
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
