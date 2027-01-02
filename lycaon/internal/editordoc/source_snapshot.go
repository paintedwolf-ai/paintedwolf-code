package editordoc

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
)

type SourceSnapshotMode uint8

const (
	// ObserveCurrent reads a draft when it has unpublished edits, otherwise disk.
	ObserveCurrent SourceSnapshotMode = iota
	// AdmitEditable reconciles and admits text for subsequent collaborative edits.
	AdmitEditable
)

// SourceSnapshot identifies the immutable text served from a resolved workspace.
// Document carries its pinned revision; Source carries the observed disk identity.
type SourceSnapshot struct {
	Document *Document
	Source   *projectsource.SourceReadResult
}

// ResolveSourceSnapshot serves the pinned document when it holds unsaved edits or
// the mode admits it for editing, and the disk observation otherwise.
func (s *Service) ResolveSourceSnapshot(ctx context.Context, p *project.Project, req projectsource.SourceReadRequest, mode SourceSnapshotMode) (*SourceSnapshot, error) {
	p = documentProject(p, req.RootID)
	// A document can end before its revision is pinned, as when another file
	// moves to its path. The path is then read again.
	for {
		snapshot, err := s.documentSnapshot(ctx, p, req, mode)
		if errors.Is(err, errDocumentRemoved) {
			continue
		}
		if snapshot != nil || err != nil {
			return snapshot, err
		}
		break
	}
	observation, err := projectsource.ObserveProjectSource(p, req)
	if err != nil {
		return nil, err
	}
	source, err := observation.Project()
	return &SourceSnapshot{Source: source}, err
}

// documentSnapshot pins the document that serves the path, or returns nil where
// the file serves itself.
func (s *Service) documentSnapshot(ctx context.Context, p *project.Project, req projectsource.SourceReadRequest, mode SourceSnapshotMode) (*SourceSnapshot, error) {
	if mode == AdmitEditable {
		d, err := s.Open(ctx, p, req.Path, req.RootID, req.DecodeAs, "", nil)
		if err != nil {
			return nil, err
		}
		if err := s.trimReadDocuments(ctx, d.ID); err != nil {
			return nil, err
		}
		pinned, err := s.pinFound(ctx, d)
		if err != nil {
			return nil, err
		}
		return &SourceSnapshot{Document: pinned}, nil
	}
	if s == nil || s.store == nil {
		return nil, nil
	}
	d, err := s.store.GetByIdentity(ctx, p.ID, p.BranchForRoot(req.RootID), req.RootID, req.Path)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !d.holdsUnsavedText() {
		return nil, nil
	}
	pinned, err := s.pinFound(ctx, d)
	if err != nil || !pinned.holdsUnsavedText() {
		return nil, err
	}
	return &SourceSnapshot{Document: pinned}, nil
}

// pinFound pins the accepted revision of a document that was just read.
func (s *Service) pinFound(ctx context.Context, d *Document) (*Document, error) {
	pinned, err := s.Pin(ctx, d.ProjectID, d.ID, 0)
	if errors.Is(err, ErrNotFound) {
		return nil, errors.Join(err, errDocumentRemoved)
	}
	return pinned, err
}
