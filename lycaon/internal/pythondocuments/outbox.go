package pythondocuments

import (
	"context"
	"errors"
	"io/fs"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// StagedFileMutation is a durable, serializable representation of one
// surviving file-overlay mutation for outbox persistence and restart replay.
type StagedFileMutation struct {
	Operation          string                         `json:"operation"`
	Target             pythonruntime.CanonicalTarget  `json:"target"`
	BaseRevision       DocumentRevision               `json:"base_revision"`
	Source             *pythonruntime.CanonicalTarget `json:"source,omitempty"`
	SourceBaseRevision *DocumentRevision              `json:"source_base_revision,omitempty"`
	Data               []byte                         `json:"data,omitempty"`
	HasModifiedBytes   bool                           `json:"has_modified_bytes,omitempty"`
	Mode               fs.FileMode                    `json:"mode,omitempty"`
	IsDir              bool                           `json:"is_dir,omitempty"`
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
			Operation:        m.op,
			Target:           m.target,
			BaseRevision:     a.pinnedBase(m.target),
			Data:             append([]byte(nil), m.data...),
			HasModifiedBytes: m.hasModifiedBytes,
			Mode:             m.mode,
			IsDir:            m.isDir,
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

// Preflight checks every surviving overlay mutation against the current host
// document store revisions without publishing or clearing the overlay.
func (a *OverlayAdapter) Preflight(ctx context.Context) error {
	if a.store == nil {
		return nil
	}
	mutations := a.SnapshotMutations()
	for _, m := range mutations {
		if err := checkTargetRevision(ctx, a.store, m.Target, m.BaseRevision); err != nil {
			return err
		}
		if m.Source != nil && m.SourceBaseRevision != nil {
			if err := checkTargetRevision(ctx, a.store, *m.Source, *m.SourceBaseRevision); err != nil {
				return err
			}
		}
	}
	return nil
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
			Target:       m.Target,
			BaseRevision: m.BaseRevision,
			Bytes:        m.Data,
			Mode:         m.Mode,
			Create:       m.Operation == "create",
		})
	case "delete":
		return store.PublishDelete(ctx, PublishDeleteRequest{
			Target:       m.Target,
			BaseRevision: m.BaseRevision,
			IsDir:        m.IsDir,
		})
	case "move":
		if m.Source == nil || m.SourceBaseRevision == nil {
			return PublishResult{}, errors.New("missing move source in outbox mutation")
		}
		return store.PublishMove(ctx, PublishMoveRequest{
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
			Target:       m.Target,
			BaseRevision: m.BaseRevision,
			Mode:         m.Mode,
		})
	default:
		return PublishResult{}, errors.New("unsupported outbox mutation operation: " + m.Operation)
	}
}
