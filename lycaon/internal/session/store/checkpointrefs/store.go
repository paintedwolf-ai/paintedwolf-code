// Package checkpointrefs persists published checkpoint manifests and their
// shared source-content references. Each operation commits on its own, with no
// transaction shared with the session store.
package checkpointrefs

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
)

var ErrMissing = errors.New("session checkpoint missing")

// Object joins a rewind path to shared source content.
type Object struct {
	Path, SHA256, Rel, GitSHA1, GitSHA256 string
	Size, StoredSize, Mode                int64
}

// Store owns the checkpoint_anchors and checkpoint_object_refs rows.
type Store struct {
	db      db.Handle
	queries *db.Queries
}

// New returns the checkpoint reference store for database.
func New(database db.Handle) *Store {
	return &Store{db: database, queries: db.New(database)}
}

// PutCheckpoint publishes a manifest and its content references together.
// When updating an existing anchor, priorRoot also matches a checkpoint written
// under the folder's key before the root moved behind a symlink.
func (s *Store) PutCheckpoint(ctx context.Context, root, priorRoot, session, anchor, sealed, manifest string, objects []Object) error {
	if priorRoot == "" {
		priorRoot = root
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	pruned, err := q.GetCheckpointPrunedAt(ctx, db.GetCheckpointPrunedAtParams{SessionID: session, AnchorID: anchor})
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	if pruned != "" {
		return fmt.Errorf("checkpoint was pruned")
	}
	count, err := q.UpdateCheckpointAnchor(ctx, db.UpdateCheckpointAnchorParams{
		SessionID: session, AnchorID: anchor, RootKey: root, PriorRootKey: priorRoot, ManifestJson: manifest,
	})
	if err != nil {
		return err
	}
	if count == 0 {
		count, err = q.PutCheckpointAnchor(ctx, db.PutCheckpointAnchorParams{
			SessionID: session, AnchorID: anchor, RootKey: root, SealedAt: sealed, ManifestJson: manifest,
		})
		if err != nil {
			return err
		}
	}
	if count == 0 {
		return fmt.Errorf("checkpoint session is missing or belongs to another root")
	}
	for _, object := range objects {
		if object.Rel != "" {
			err = q.InsertCheckpointSourceObject(ctx, db.InsertCheckpointSourceObjectParams{
				Sha256: object.SHA256, Size: object.Size, StoredSize: object.StoredSize,
				StorageRelpath: object.Rel, GitOidSha1: object.GitSHA1, GitOidSha256: object.GitSHA256,
			})
			if err != nil {
				return err
			}
		}
		err = q.InsertCheckpointObjectRef(ctx, db.InsertCheckpointObjectRefParams{
			SessionID: session, AnchorID: anchor, Path: object.Path, Sha256: object.SHA256,
			OriginalSize: object.Size, Mode: object.Mode,
		})
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) ReadCheckpoint(ctx context.Context, root, session, anchor string) (string, error) {
	row, err := s.queries.GetCheckpointManifest(ctx, db.GetCheckpointManifestParams{
		RootKey: root, SessionID: session, AnchorID: anchor,
	})
	if db.IsNoRows(err) {
		return "", ErrMissing
	}
	if err != nil {
		return "", err
	}
	if row.PrunedAt != "" {
		return "", fmt.Errorf("checkpoint content was pruned at %s", row.PrunedAt)
	}
	return row.ManifestJson, nil
}

func (s *Store) DropCheckpoint(ctx context.Context, session, anchor string) error {
	return s.queries.DeleteCheckpointAnchors(ctx, db.DeleteCheckpointAnchorsParams{SessionID: session, AnchorID: anchor})
}

func (s *Store) DropRootCheckpoints(ctx context.Context, projectID, root string) error {
	return s.queries.DeleteRootCheckpointAnchors(ctx, db.DeleteRootCheckpointAnchorsParams{ProjectID: projectID, RootKey: root})
}

// ReadCheckpointForRewind reads metadata by its durable session and anchor,
// independently of the project's current primary root or blob retention.
func (s *Store) ReadCheckpointForRewind(ctx context.Context, session, anchor string) (string, error) {
	raw, err := s.queries.GetCheckpointRewindManifest(ctx, db.GetCheckpointRewindManifestParams{
		SessionID: session, AnchorID: anchor,
	})
	if db.IsNoRows(err) {
		return "", ErrMissing
	}
	return raw, err
}
