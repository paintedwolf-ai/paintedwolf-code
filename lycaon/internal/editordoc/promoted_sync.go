package editordoc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

// PromotedDocumentSync carries promotion authorship and path for a landed file.
type PromotedDocumentSync struct {
	RootID     string
	Path       string
	SessionID  string
	JobID      string
	Turn       int
	ToolCallID string
	ToolName   string
	Deleted    bool
}

// PromotedDocumentResult captures pre- and post-promotion text identities for ledger recording.
type PromotedDocumentResult struct {
	DocumentID string
	TextBefore *sourceledger.TextState
	TextAfter  *sourceledger.TextState
}

// PromotedDocumentHold keeps open editor documents consistent with one overlay
// promotion: their imports become durable in the promotion transaction or not at all.
type PromotedDocumentHold interface {
	// ObserveLanded reads a held file while the transaction still permits access.
	ObserveLanded(ctx context.Context, ref PathRef, sha256 string)
	// Stage imports landed bytes into the held documents' live replicas without
	// persisting them. Documents that cannot be staged are left to external observation.
	Stage(ctx context.Context, syncs []PromotedDocumentSync) map[PathRef]PromotedDocumentResult
	// CommitTx writes the staged imports inside the promotion transaction.
	CommitTx(ctx context.Context, tx *sql.Tx) error
	// Release publishes committed imports, discards the rest, and re-observes
	// held paths that were not imported. Only the first call has an effect.
	Release(ctx context.Context, committed bool)
}

type heldPromotedDocument struct {
	id       string
	release  func()
	encoding string
	parent   string
	read     *projectsource.SourceReadResult
}

type stagedPromotedDocument struct {
	ref      PathRef
	previous int64
	replica  *stagedReplica
}

type promotedDocumentHold struct {
	service    *Service
	project    *project.Project
	held       map[PathRef]*heldPromotedDocument
	staged     []stagedPromotedDocument
	unlockOps  func()
	unlockDocs func()
	written    bool
	released   bool
}

// HoldPromotedDocuments reserves the sources of open documents at promotion
// paths before any bytes land, so external observation cannot import the
// promoted bytes without their promotion attribution.
func (s *Service) HoldPromotedDocuments(ctx context.Context, p *project.Project, refs []PathRef) (PromotedDocumentHold, error) {
	if s == nil || s.store == nil || p == nil {
		return &promotedDocumentHold{service: s, project: p}, nil
	}
	return s.holdPromotedDocuments(ctx, p, refs)
}

func (f filesystemSynchronizer) holdPromotedDocuments(ctx context.Context, p *project.Project, refs []PathRef) (PromotedDocumentHold, error) {
	s := f.s
	hold := &promotedDocumentHold{service: s, project: p, held: make(map[PathRef]*heldPromotedDocument)}
	seen := make(map[PathRef]struct{}, len(refs))
	for _, ref := range refs {
		ref.RootID = strings.TrimSpace(ref.RootID)
		if ref.RootID == "" || ref.Path == "" {
			continue
		}
		if _, dup := seen[ref]; dup {
			return nil, ErrOperationConflict
		}
		seen[ref] = struct{}{}
	}
	s.ops.RLock()
	defer s.ops.RUnlock()
	for ref := range seen {
		d, err := s.store.GetByIdentity(ctx, p.ID, p.BranchForRoot(ref.RootID), ref.RootID, ref.Path)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			hold.releaseSources()
			return nil, err
		}
		release, err := s.reserveDocumentSource(ctx, p, d)
		// Another file operation owns the path; observation settles the document after it.
		if errors.Is(err, projectsource.ErrSourceBusy) {
			continue
		}
		if err != nil {
			hold.releaseSources()
			return nil, err
		}
		hold.held[ref] = &heldPromotedDocument{id: d.ID, release: release}
	}
	return hold, nil
}

func (h *promotedDocumentHold) ObserveLanded(ctx context.Context, ref PathRef, sha256 string) {
	held := h.held[ref]
	if held == nil || h.released || h.unlockDocs != nil {
		return
	}
	d, err := h.service.store.GetByIdentity(ctx, h.project.ID, h.project.BranchForRoot(ref.RootID), ref.RootID, ref.Path)
	if err != nil {
		slog.WarnContext(ctx, "read held document failed", "path", ref.Path, "err", err)
		return
	}
	if d.ID != held.id {
		return
	}
	_, read, err := observeDocumentSource(h.project, d)
	if err != nil {
		slog.WarnContext(ctx, "observe promoted document failed", "path", ref.Path, "err", err)
		return
	}
	if validateEditableSource(read) != nil || read.SHA256 != sha256 {
		return
	}
	// Only the text is authoritative. Writable reflects temporary permissions.
	held.read, held.encoding, held.parent = read, d.Encoding, d.OutsideParentBinding
}

func (h *promotedDocumentHold) Stage(ctx context.Context, syncs []PromotedDocumentSync) map[PathRef]PromotedDocumentResult {
	if h == nil || h.released || len(h.held) == 0 || h.unlockDocs != nil {
		return nil
	}
	s := h.service
	type target struct {
		held *heldPromotedDocument
		req  PromotedDocumentSync
	}
	targets := make([]target, 0, len(syncs))
	ids := make([]string, 0, len(syncs))
	for _, req := range syncs {
		held := h.held[PathRef{RootID: strings.TrimSpace(req.RootID), Path: req.Path}]
		if held == nil || held.read == nil || req.Deleted {
			continue
		}
		targets = append(targets, target{held: held, req: req})
		ids = append(ids, held.id)
	}
	if len(targets) == 0 {
		return nil
	}
	s.ops.RLock()
	h.unlockOps = s.ops.RUnlock
	h.unlockDocs = s.lockDocuments(ids)
	results := make(map[PathRef]PromotedDocumentResult, len(targets))
	for _, t := range targets {
		staged, result, err := s.stagePromotedDocument(ctx, h.project, t.held, t.req)
		if err != nil {
			slog.WarnContext(ctx, "stage promoted document failed", "path", t.req.Path, "err", err)
			continue
		}
		if staged == nil {
			continue
		}
		h.staged = append(h.staged, *staged)
		results[staged.ref] = result
	}
	return results
}

func (h *promotedDocumentHold) CommitTx(ctx context.Context, tx *sql.Tx) error {
	if h == nil || h.released || len(h.staged) == 0 {
		return nil
	}
	for i := range h.staged {
		staged := &h.staged[i]
		if err := h.service.store.UpdateCASTx(ctx, tx, &staged.replica.next, staged.previous); err != nil {
			return err
		}
	}
	h.written = true
	return nil
}

func (h *promotedDocumentHold) Release(ctx context.Context, committed bool) {
	if h == nil || h.released {
		return
	}
	h.released = true
	s := h.service
	publish := committed && h.written
	imported := make(map[PathRef]struct{}, len(h.staged))
	for i := range h.staged {
		staged := &h.staged[i]
		s.settleStagedReplica(ctx, staged.replica, publish)
		if publish {
			imported[staged.ref] = struct{}{}
			s.changed(ctx, &staged.replica.next, true)
			s.noteEntry(ctx, h.project, &staged.replica.next)
		}
	}
	if h.unlockDocs != nil {
		h.unlockDocs()
	}
	if h.unlockOps != nil {
		h.unlockOps()
	}
	h.releaseSources()
	var pending []PathRef
	for ref := range h.held {
		if _, ok := imported[ref]; !ok {
			pending = append(pending, ref)
		}
	}
	if len(pending) == 0 {
		return
	}
	// Observation skipped these paths while they were reserved.
	if err := s.ObserveExternal(context.WithoutCancel(ctx), h.project, pending); err != nil {
		slog.WarnContext(ctx, "observe promoted documents failed", "err", err)
	}
}

func (h *promotedDocumentHold) releaseSources() {
	for _, held := range h.held {
		held.release()
		held.read = nil
	}
}

func documentInWorkspace(p *project.Project, d *Document) bool {
	return checkWorkspace(p, d) == nil
}

// stagePromotedDocument prepares one held document's import under its document lock.
func (f filesystemSynchronizer) stagePromotedDocument(ctx context.Context, p *project.Project, held *heldPromotedDocument, req PromotedDocumentSync) (*stagedPromotedDocument, PromotedDocumentResult, error) {
	s := f.s
	d, err := s.store.Get(ctx, held.id)
	if errors.Is(err, ErrNotFound) {
		return nil, PromotedDocumentResult{}, nil
	}
	if err != nil {
		return nil, PromotedDocumentResult{}, err
	}
	ref := PathRef{RootID: d.RootID, Path: d.Path}
	read := held.read
	if ref.RootID != strings.TrimSpace(req.RootID) || ref.Path != req.Path || !documentInWorkspace(p, d) ||
		d.Encoding != held.encoding || d.OutsideParentBinding != held.parent || d.BaseSHA256 == read.SHA256 {
		return nil, PromotedDocumentResult{}, nil
	}

	result := PromotedDocumentResult{DocumentID: d.ID}
	if checkpoint, err := s.publicationCheckpoint(ctx, d); err == nil {
		result.TextBefore, _ = s.publicationTextState(ctx, d, checkpoint)
		if result.TextBefore != nil {
			result.TextBefore.Revision = d.Revision
		}
	}
	toolName := strings.TrimSpace(req.ToolName)
	if toolName == "" {
		return nil, PromotedDocumentResult{}, fmt.Errorf("editordoc: tool name required for promoted sync")
	}
	d.authorship = authorshipContext{
		sessionID:  strings.TrimSpace(req.SessionID),
		jobID:      strings.TrimSpace(req.JobID),
		turn:       req.Turn,
		toolCallID: strings.TrimSpace(req.ToolCallID),
		toolName:   toolName,
	}
	previous := d.Revision
	replica, err := s.stagePublishedReplica(ctx, d, read, textActor{kind: actorAgent}, nil)
	if err != nil {
		return nil, PromotedDocumentResult{}, err
	}
	// The replica entry still carries the committed revision, so text state reads use the pre-image document.
	if checkpoint, err := s.stagedCheckpoint(ctx, replica); err == nil {
		result.TextAfter, _ = s.publicationTextState(ctx, d, checkpoint)
		if result.TextAfter != nil {
			result.TextAfter.Revision = replica.next.Revision
		}
	}
	return &stagedPromotedDocument{ref: ref, previous: previous, replica: replica}, result, nil
}

// stagedCheckpoint reads the checkpoint of a staged, not yet durable replica.
func (f filesystemSynchronizer) stagedCheckpoint(ctx context.Context, staged *stagedReplica) ([]byte, error) {
	s := f.s
	s.replicas.mu.Lock()
	defer s.replicas.mu.Unlock()
	if s.replicas.entries[staged.next.ID] != staged.entry {
		return nil, errors.New("staged replica is no longer resident")
	}
	snapshot, err := s.replicas.engine.Call(ctx, documentcore.Request{Action: "inspect", Handle: staged.entry.handle, Checkpoint: true})
	if err != nil {
		return nil, err
	}
	if snapshot.Text != staged.next.Draft {
		return nil, errors.New("staged text does not match its CRDT checkpoint")
	}
	return snapshot.Checkpoint, nil
}
