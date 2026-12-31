package pythondocuments

import (
	"context"
	"errors"
	"io/fs"
	"sort"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

type survivingMutation struct {
	key                 CanonicalKey
	seq                 uint64
	op                  string // a pythonruntime workspace operation or "set_times"
	target              pythonruntime.CanonicalTarget
	source              *pythonruntime.CanonicalTarget
	data                []byte
	hasModifiedBytes    bool
	mode                fs.FileMode
	isDir               bool
	afterChild          *int64
	accessTime          *time.Time
	modifyTime          *time.Time
	parentOpID          string
	writeOriginFrame    *pythonruntime.DeclaredFrame
	flushCloseFrame     *pythonruntime.DeclaredFrame
	origin              evidence.ExternalContent
	originTracked       bool
	preservedOriginPath string
}

// Settle publishes surviving net workspace mutations in stable recorded
// mutation order when cleanCompletion is true, or discards all unpublished
// overlay mutations with zero host publication calls when cleanCompletion is
// false.
func (a *OverlayAdapter) Settle(ctx context.Context, cleanCompletion bool) (*pythonruntime.SettlementReport, error) {
	a.mu.Lock()
	mutations := a.collectSurvivingMutationsLocked()
	if !cleanCompletion {
		report := &pythonruntime.SettlementReport{
			CleanCompletion: false,
		}
		for _, m := range mutations {
			report.Discarded = append(report.Discarded, m.target)
		}
		clear(a.overlay)
		a.mu.Unlock()
		return report, nil
	}
	a.mu.Unlock()

	report := &pythonruntime.SettlementReport{
		CleanCompletion: true,
	}
	if a.store == nil || len(mutations) == 0 {
		a.mu.Lock()
		clear(a.overlay)
		a.mu.Unlock()
		return report, nil
	}

	directories := trackDirectoryTimes(a.store, a.pins, mutations)
	settleParentOpID := pythonruntime.ParentOperationID(ctx)
	for _, m := range mutations {
		parents := directories.pendingParents(ctx, m)
		res, baseRev, err := a.publishOne(ctx, m)
		parentOpID := settleParentOpID
		if parentOpID == "" {
			parentOpID = m.parentOpID
		}
		if err != nil {
			// If a two-step operation (such as a modified-bytes move) committed
			// the destination before failing on source cleanup, record the
			// committed destination change so reported effects match disk state.
			if res.CommittedRevision.HasIdentity() {
				committed := res.CommittedRevision
				partialOp := m.op
				if partialOp == pythonruntime.WorkspaceMove {
					if baseRev.Absent {
						partialOp = pythonruntime.WorkspaceCreate
					} else {
						partialOp = pythonruntime.WorkspaceWrite
					}
				}
				report.Published = append(report.Published, pythonruntime.PublishedChange{
					Target:            m.target,
					Operation:         partialOp,
					BaseRevision:      baseRev.Identity(),
					CommittedRevision: committed.Identity(),
					BytesWritten:      res.BytesWritten,
				})
				a.recordPublication(parentOpID, survivingMutation{
					key:              m.key,
					seq:              m.seq,
					op:               partialOp,
					target:           m.target,
					data:             m.data,
					hasModifiedBytes: m.hasModifiedBytes,
					mode:             m.mode,
					parentOpID:       m.parentOpID,
					writeOriginFrame: m.writeOriginFrame,
					flushCloseFrame:  m.flushCloseFrame,
				}, baseRev, &committed, res.BytesWritten, nil, true)
				_ = a.pins.AdvanceAfterCommit(m.target, committed)
				a.mu.Lock()
				delete(a.overlay, m.key)
				a.mu.Unlock()
			}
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
			a.recordPublication(parentOpID, m, baseRev, nil, 0, conflict, len(report.Published) > 0)
			return report, err
		}

		directories.childCommitted(ctx, parents)
		committed := res.CommittedRevision
		change := pythonruntime.PublishedChange{
			Target:            m.target,
			Operation:         m.op,
			PreviousTarget:    m.source,
			BaseRevision:      baseRev.Identity(),
			CommittedRevision: committed.Identity(),
			BytesWritten:      res.BytesWritten,
		}
		report.Published = append(report.Published, change)
		a.recordPublication(parentOpID, m, baseRev, &committed, res.BytesWritten, nil, false)

		if err := a.pins.AdvanceAfterCommit(m.target, committed); err != nil {
			report.CleanCompletion = false
			report.PartialFailure = err
			report.PartialFailureError = err.Error()
			return report, err
		}
		if m.source != nil {
			_ = a.pins.AdvanceAfterCommit(*m.source, DocumentRevision{
				RootID: m.source.RootID,
				Branch: m.source.Branch,
				Absent: true,
			})
		}

		// Clear the committed entry from the overlay so continuing contexts
		// observe the committed state fresh.
		a.mu.Lock()
		delete(a.overlay, m.key)
		if m.source != nil {
			delete(a.overlay, a.canonicalKey(*m.source))
		}
		a.mu.Unlock()
	}

	return report, nil
}

func (n *overlayNode) timeMutationLocked(key CanonicalKey) (survivingMutation, bool) {
	if n.kind == nodeTombstone || !n.metadataModified || (!n.atimeExplicit && !n.mtimeExplicit) {
		return survivingMutation{}, false
	}
	m := survivingMutation{
		key:              key,
		seq:              n.metadataSeq,
		op:               "set_times",
		target:           n.target,
		isDir:            n.kind == nodeDir,
		parentOpID:       n.metadataParentOpID,
		writeOriginFrame: n.writeOriginFrame,
		flushCloseFrame:  n.flushCloseFrame,
	}
	if m.parentOpID == "" {
		m.parentOpID = n.parentOpID
	}
	// Publish file times after content. Directory times follow all children.
	if !m.isDir && m.seq <= n.mutationSeq {
		m.seq = n.mutationSeq + 1
	}
	if n.atimeExplicit {
		t := n.accessTime
		m.accessTime = &t
	}
	if n.mtimeExplicit {
		t := n.modTime
		m.modifyTime = &t
	}
	return m, true
}

func (a *OverlayAdapter) collectSurvivingMutationsLocked() []survivingMutation {
	// Identify host source paths subsumed by a surviving move so we do not
	// emit a redundant delete alongside PublishMove.
	subsumedSources := make(map[CanonicalKey]bool)
	for _, n := range a.overlay {
		if n.kind != nodeTombstone && n.originTarget != nil {
			subsumedSources[a.canonicalKey(*n.originTarget)] = true
		}
	}

	out := make([]survivingMutation, 0, len(a.overlay))
	for k, n := range a.overlay {
		if k.Namespace != pythonruntime.NamespaceWorkspace {
			continue
		}
		n.mu.Lock()
		kind := n.kind
		target := n.target
		data := append([]byte(nil), n.data...)
		mode := n.mode
		origin := n.originTarget
		modified := n.contentModified
		seq := n.mutationSeq
		times, setTimes := n.timeMutationLocked(k)
		parentOpID := n.parentOpID
		created := n.createdInOverlay
		wFrame := n.writeOriginFrame
		fcFrame := n.flushCloseFrame
		originContent := n.origin.Clone()
		originTracked := n.originTracked
		var preservedOriginPath string
		if n.keptHostContent && n.hostPath != "" {
			preservedOriginPath = n.hostPath
		}
		n.mu.Unlock()

		switch kind {
		case nodeTombstone:
			if subsumedSources[k] {
				continue
			}
			out = append(out, survivingMutation{
				key:              k,
				seq:              seq,
				op:               pythonruntime.WorkspaceDelete,
				target:           target,
				isDir:            mode&fs.ModeDir != 0,
				parentOpID:       parentOpID,
				writeOriginFrame: wFrame,
				flushCloseFrame:  fcFrame,
			})
		case nodeDir:
			if origin != nil {
				src := *origin
				out = append(out, survivingMutation{
					key:              k,
					seq:              seq,
					op:               pythonruntime.WorkspaceMove,
					target:           target,
					source:           &src,
					mode:             mode,
					isDir:            true,
					parentOpID:       parentOpID,
					writeOriginFrame: wFrame,
					flushCloseFrame:  fcFrame,
				})
			} else if created {
				out = append(out, survivingMutation{
					key:              k,
					seq:              seq,
					op:               pythonruntime.WorkspaceMkdir,
					target:           target,
					mode:             mode,
					isDir:            true,
					parentOpID:       parentOpID,
					writeOriginFrame: wFrame,
					flushCloseFrame:  fcFrame,
				})
			}
		case nodeFile, nodeSymlink:
			if origin != nil {
				src := *origin
				out = append(out, survivingMutation{
					key:                 k,
					seq:                 seq,
					op:                  pythonruntime.WorkspaceMove,
					target:              target,
					source:              &src,
					data:                data,
					hasModifiedBytes:    modified,
					mode:                mode,
					parentOpID:          parentOpID,
					writeOriginFrame:    wFrame,
					flushCloseFrame:     fcFrame,
					origin:              originContent,
					originTracked:       originTracked,
					preservedOriginPath: preservedOriginPath,
				})
			} else if modified || created {
				op := pythonruntime.WorkspaceWrite
				if pin, ok := a.pins.Get(target); ok && pin.BaseRevision.Absent {
					op = pythonruntime.WorkspaceCreate
				}
				out = append(out, survivingMutation{
					key:                 k,
					seq:                 seq,
					op:                  op,
					target:              target,
					data:                data,
					hasModifiedBytes:    true,
					mode:                mode,
					parentOpID:          parentOpID,
					writeOriginFrame:    wFrame,
					flushCloseFrame:     fcFrame,
					origin:              originContent,
					originTracked:       originTracked,
					preservedOriginPath: preservedOriginPath,
				})
			}
		}
		if setTimes {
			out = append(out, times)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].directoryTimes() != out[j].directoryTimes() {
			return out[j].directoryTimes()
		}
		if out[i].seq != out[j].seq {
			return out[i].seq < out[j].seq
		}
		return out[i].key.RelPath < out[j].key.RelPath
	})
	return out
}

func (t *RevisionPinTable) pinnedBase(target pythonruntime.CanonicalTarget) DocumentRevision {
	if pin, ok := t.Get(target); ok {
		return pin.BaseRevision
	}
	return absentDocumentRevision(target)
}

func (a *OverlayAdapter) publishOne(ctx context.Context, m survivingMutation) (PublishResult, DocumentRevision, error) {
	baseRev := a.pins.pinnedBase(m.target)
	if m.afterChild != nil {
		baseRev.ModTimeUnixNano = *m.afterChild
	}
	switch m.op {
	case pythonruntime.WorkspaceCreate, pythonruntime.WorkspaceWrite:
		res, err := a.store.PublishWrite(ctx, PublishWriteRequest{
			Target:              m.target,
			BaseRevision:        baseRev,
			Bytes:               m.data,
			Mode:                m.mode,
			Create:              m.op == pythonruntime.WorkspaceCreate,
			OriginExternal:      m.origin.Held,
			OriginURLs:          m.origin.URLs,
			HasOriginURLs:       m.originTracked,
			PreservedOriginPath: m.preservedOriginPath,
		})
		return res, baseRev, err
	case pythonruntime.WorkspaceDelete:
		res, err := a.store.PublishDelete(ctx, PublishDeleteRequest{
			Target:       m.target,
			BaseRevision: baseRev,
			IsDir:        m.isDir,
		})
		return res, baseRev, err
	case "set_times":
		res, err := a.store.PublishSetTimes(ctx, PublishSetTimesRequest{
			Target:       m.target,
			BaseRevision: baseRev,
			Access:       m.accessTime,
			Modify:       m.modifyTime,
			IsDir:        m.isDir,
		})
		return res, baseRev, err
	case pythonruntime.WorkspaceMove:
		srcBase := a.pins.pinnedBase(*m.source)
		res, err := a.store.PublishMove(ctx, PublishMoveRequest{
			Source:              *m.source,
			SourceBaseRevision:  srcBase,
			Target:              m.target,
			TargetBaseRevision:  baseRev,
			HasModifiedBytes:    m.hasModifiedBytes,
			Bytes:               m.data,
			Mode:                m.mode,
			OriginExternal:      m.origin.Held,
			OriginURLs:          m.origin.URLs,
			HasOriginURLs:       m.originTracked,
			PreservedOriginPath: m.preservedOriginPath,
		})
		return res, baseRev, err
	case pythonruntime.WorkspaceMkdir:
		res, err := a.store.PublishMkdir(ctx, PublishMkdirRequest{
			Target:       m.target,
			BaseRevision: baseRev,
			Mode:         m.mode,
		})
		return res, baseRev, err
	default:
		return PublishResult{}, baseRev, errors.New("unsupported settlement mutation operation: " + m.op)
	}
}

func (a *OverlayAdapter) recordPublication(parentOpID string, m survivingMutation, baseRev DocumentRevision, committed *DocumentRevision, bytesWritten int64, conflict *pythonruntime.RevisionConflict, partialFailure bool) {
	if a.evidence == nil {
		return
	}
	a.mu.Lock()
	opID := a.allocOpIDLocked()
	a.mu.Unlock()
	var prevCopy *pythonruntime.CanonicalTarget
	if m.source != nil {
		c := *m.source
		prevCopy = &c
	}
	count := 0
	if committed != nil && m.hasModifiedBytes && !m.isDir {
		count = secretmatch.CountReferenceTokens(m.data)
	}
	a.evidence.RecordPublication(PublicationRecord{
		ReferenceCount:    count,
		ExecutionID:       a.executionID,
		OperationID:       opID,
		ParentOperationID: parentOpID,
		Target:            m.target,
		Operation:         m.op,
		IsDir:             m.isDir,
		PreviousTarget:    prevCopy,
		BaseRevision:      baseRev,
		CommittedRevision: committed,
		BytesWritten:      bytesWritten,
		Conflict:          conflict,
		PartialFailure:    partialFailure,
		WriteOriginFrame:  m.writeOriginFrame,
		FlushCloseFrame:   m.flushCloseFrame,
		RecordedAt:        a.now().UTC(),
	})
}
