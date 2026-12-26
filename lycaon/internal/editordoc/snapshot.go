package editordoc

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
)

// Pin freezes a bounded read against an exact accepted CRDT state. Later edits
// cannot change either its text or the filesystem precondition it observed.
func (c *SnapshotService) Pin(ctx context.Context, projectID, id string, expected int64) (*Document, error) {
	s := c.s
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.docLocks.lock(documentLockKey(id))
	defer unlock()
	d, err := s.checked(ctx, id, projectID)
	if err != nil {
		return nil, err
	}
	return s.pinRevision(ctx, d, expected)
}

// pinRevision retains the present revision or returns a retained one.
func (c savePublisher) pinRevision(ctx context.Context, d *Document, revision int64) (*Document, error) {
	if revision > 0 && revision != d.Revision {
		return c.pinnedDocument(ctx, d, revision)
	}
	return c.pinCurrent(ctx, d, nil)
}

func (c savePublisher) pinCurrent(ctx context.Context, d *Document, pin *savePin) (*Document, error) {
	s := c.s
	s.replicas.mu.Lock()
	defer s.replicas.mu.Unlock()
	entry, err := s.loadReplica(ctx, d)
	if err != nil {
		return nil, err
	}
	snapshot, err := s.replicas.engine.Call(ctx, documentcore.Request{Action: "inspect", OmitText: true, Handle: entry.handle, Checkpoint: true})
	if err != nil {
		return nil, err
	}
	if err := s.store.pinSnapshot(ctx, d, &entry.head, snapshot.Checkpoint, pin); err != nil {
		return nil, err
	}
	d.pinnedCheckpoint = snapshot.Checkpoint
	d.CRDTUpdate, d.StateVector, d.Epoch = snapshot.Checkpoint, snapshot.Vector, entry.head.Epoch
	d.PublishedRevision = entry.head.PublishedRevision
	s.projectWorkspacePresentation(ctx, d)
	return s.withParticipants(ctx, d), nil
}

func (c savePublisher) pinnedDocument(ctx context.Context, current *Document, revision int64) (*Document, error) {
	s := c.s
	var payload []byte
	err := s.store.db.QueryRowContext(ctx, `SELECT payload FROM editor_document_snapshots WHERE document_id=? AND revision=?`, current.ID, revision).Scan(s.store.bytes(ctx, &current.ID, &revision, "snapshot_payload", &payload))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRevisionConflict
	}
	if err != nil {
		return nil, err
	}
	d, err := decodeSnapshot(payload)
	if err != nil {
		return nil, err
	}
	if d.ID != current.ID || d.ProjectID != current.ProjectID || d.Revision != revision {
		return nil, ErrRevisionConflict
	}
	s.projectWorkspacePresentation(ctx, d)
	return d, nil
}

// PinSave reserves the exact draft for one save, independently of subsequent typing.
func (c *SnapshotService) PinSave(ctx context.Context, projectID, id, clientID, operationID string) (*Document, error) {
	s := c.s
	if _, err := uuid.Parse(operationID); err != nil {
		return nil, ErrOperationConflict
	}
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, ErrReplicaIdentity
	}
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.docLocks.lock(documentLockKey(id))
	defer unlock()
	d, err := s.checked(ctx, id, projectID)
	if err != nil {
		return nil, err
	}
	revision, err := s.store.savePinRevision(ctx, id, clientID, operationID)
	if err != nil {
		return nil, err
	}
	if revision > 0 {
		return s.pinnedDocument(ctx, d, revision)
	}
	existing, err := s.store.Mutation(ctx, operationID)
	if err == nil {
		if existing.DocumentID != id || existing.ClientID != clientID {
			return nil, ErrOperationConflict
		}
		if err := s.replicaProjection(ctx, d, nil); err != nil {
			return nil, err
		}
		d.SaveRevision = existing.DraftRevision
		return s.withParticipants(ctx, d), nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return s.pinCurrent(ctx, d, &savePin{operationID: operationID, clientID: clientID})
}
