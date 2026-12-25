package editordoc

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcebranch"
)

const readDocumentBytes = 64 << 20
const readDocumentCount = 64

// trimReadDocuments evicts clean, unjoined documents past the read budget, least
// recently opened first; joined documents keep their identities for disconnected replicas.
func (e agentEditPlanner) trimReadDocuments(ctx context.Context, keep string) error {
	return e.evictReadDocuments(ctx, keep, "")
}

func (e agentEditPlanner) releaseClosedOutsideDocuments(ctx context.Context, projectID string) error {
	return e.evictReadDocuments(ctx, "", projectID)
}

type readDocumentVictim struct {
	id, projectID string
	outside       bool
}

func (e agentEditPlanner) evictReadDocuments(ctx context.Context, keep, outsideProject string) error {
	s := e.s
	s.ops.Lock()
	defer s.ops.Unlock()
	rows, err := s.store.db.QueryContext(ctx, `SELECT d.id,d.project_id,r.kind='outside',
 length(CAST(d.draft AS BLOB))+length(CAST(d.base_content AS BLOB))+length(h.checkpoint)+length(h.published_checkpoint)
 +COALESCE((SELECT SUM(length(payload)) FROM editor_document_snapshots WHERE document_id=d.id),0)
 FROM editor_documents d JOIN editor_replica_heads h ON h.document_id=d.id
 JOIN project_roots r ON r.id=d.root_id
 WHERE (?='' OR (d.project_id=? AND r.kind='outside' AND NOT EXISTS (
   SELECT 1 FROM source_chat_files c JOIN sessions s ON s.id=c.session_id WHERE c.file_id=d.file_id
 )))
 AND d.dirty=0 AND d.diverged=0 AND d.held_agent_version_id=''
 AND NOT EXISTS (SELECT 1 FROM editor_document_changes c WHERE c.document_id=d.id)
 AND NOT EXISTS (SELECT 1 FROM editor_agent_receipts a WHERE a.document_id=d.id)
 AND NOT EXISTS (SELECT 1 FROM editor_replica_receipts r WHERE r.document_id=d.id AND r.command_history IS NOT NULL)
 AND NOT EXISTS (SELECT 1 FROM source_text_contributions c WHERE c.document_id=d.id AND c.revision>1 AND c.origin!='external')
 AND NOT EXISTS (SELECT 1 FROM editor_document_retention t WHERE t.document_id=d.id)
 AND NOT EXISTS (SELECT 1 FROM editor_replicas r WHERE r.document_id=d.id)
 AND NOT EXISTS (SELECT 1 FROM editor_save_pins p WHERE p.document_id=d.id)
 AND NOT EXISTS (SELECT 1 FROM editor_mutations m WHERE m.document_id=d.id)
 AND NOT EXISTS (SELECT 1 FROM source_version_text_states v WHERE v.document_id=d.id)
 ORDER BY (d.id=?) DESC,d.opened_at DESC,d.id`, outsideProject, outsideProject, keep)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var victims []readDocumentVictim
	var bytes, count int64
	for rows.Next() {
		var victim readDocumentVictim
		var size int64
		if err := rows.Scan(&victim.id, &victim.projectID, &victim.outside, &size); err != nil {
			return err
		}
		s.presenceMu.Lock()
		active := len(s.participants[victim.id]) > 0
		s.presenceMu.Unlock()
		if active {
			continue
		}
		bytes += size
		count++
		if victim.id != keep && (outsideProject != "" || bytes > readDocumentBytes || count > readDocumentCount) {
			victims = append(victims, victim)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, victim := range victims {
		if err := e.evictReadDocument(ctx, victim); err != nil {
			return err
		}
	}
	return nil
}

func (e agentEditPlanner) evictReadDocument(ctx context.Context, victim readDocumentVictim) error {
	s := e.s
	err := s.store.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM source_text_contributions WHERE document_id=?`, victim.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM editor_documents WHERE id=?`, victim.id); err != nil {
			return err
		}
		if victim.outside {
			return db.ReleaseOutsideFiles(ctx, db.New(tx), victim.projectID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.replicas.mu.Lock()
	s.replicas.evict(ctx, victim.id)
	s.replicas.mu.Unlock()
	s.agentReads.mu.Lock()
	defer s.agentReads.mu.Unlock()
	for key := range s.agentReads.bases {
		if key.document == victim.id {
			delete(s.agentReads.bases, key)
		}
	}
	return nil
}

// reserveDocumentSource holds the document's file until release. A move that
// has not settled, or settled since d was read, refuses the reservation, so no
// reader or writer uses a path the document has left.
func (o documentOpener) reserveDocumentSource(ctx context.Context, p *project.Project, d *Document) (func(), error) {
	s := o.s
	release, err := s.sourcePaths.ReserveSourcePath(rootPath(p, d.RootID), d.Path)
	if err != nil {
		return nil, err
	}
	if err := s.requireDocumentPlace(ctx, d); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// settlePlace ends an operation that moves the file at the path, so that opening
// it finds each document with its own file. It waits for one that still runs
// and finishes one that stopped, and reports whether there was any. The caller
// holds no document and no file.
func (o documentOpener) settlePlace(ctx context.Context, p *project.Project, rootID, path string) (bool, error) {
	operations := o.s.operations
	if operations == nil {
		return false, nil
	}
	branch := p.BranchForRoot(rootID)
	ended := ""
	for {
		held, err := operations.UnsettledOperation(ctx, p.ID, branch, rootID, path)
		if err != nil || held == "" {
			return ended != "", err
		}
		if held == ended {
			return false, &projectsource.UnfinishedOperationError{Path: path}
		}
		if err := operations.SettleOperation(ctx, held); err != nil {
			slog.WarnContext(ctx, "finish a file operation before opening", "operation_id", held, "err", err)
		}
		ended = held
	}
}

func (o documentOpener) requireDocumentPlace(ctx context.Context, d *Document) error {
	s := o.s
	if s.operations != nil {
		unsettled, err := s.operations.UnsettledOperation(ctx, d.ProjectID, d.BranchID, d.RootID, d.Path)
		if err != nil {
			return err
		}
		if unsettled != "" {
			return &projectsource.UnfinishedOperationError{Path: d.Path}
		}
	}
	var rootID, path string
	err := s.store.db.QueryRowContext(ctx, `SELECT root_id, path FROM editor_documents WHERE id=?`, d.ID).Scan(&rootID, &path)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err == nil && (rootID != d.RootID || path != d.Path) {
		return ErrRevisionConflict
	}
	return err
}

// sourceTaken reports a file that a move or another operation holds.
func sourceTaken(err error) bool {
	return errors.Is(err, projectsource.ErrSourceBusy) || errors.Is(err, ErrRevisionConflict)
}

// keyedLocks hands out one mutex per live key.
type keyedLocks struct {
	mu    sync.Mutex
	locks map[string]*keyedLock
}

type keyedLock struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedLocks) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*keyedLock)
	}
	l := k.locks[key]
	if l == nil {
		l = &keyedLock{}
		k.locks[key] = l
	}
	l.refs++
	k.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		k.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}

// Distinct, sorted document IDs give transactions a consistent lock order.
func (o documentOpener) lockDocuments(ids []string) func() {
	s := o.s
	release := make([]func(), 0, len(ids))
	for _, id := range ids {
		release = append(release, s.docLocks.lock(documentLockKey(id)))
	}
	return func() {
		for i := len(release) - 1; i >= 0; i-- {
			release[i]()
		}
	}
}

func documentLockKey(id string) string { return "doc\x00" + strings.TrimSpace(id) }

func identityLockKey(projectID, rootID, path string) string {
	return "path\x00" + projectID + "\x00" + rootID + "\x00" + path
}

func (o documentOpener) liveRootPath(ctx context.Context, projectID string, branch sourcebranch.ID, rootID string) (string, error) {
	s := o.s
	if s.roots == nil {
		return "", ErrNotFound
	}
	p, err := s.projectBranch(ctx, projectID, branch)
	if err != nil {
		return "", err
	}
	path := rootPath(p, rootID)
	if path == "" {
		return "", ErrRootDetached
	}
	return path, nil
}

func (o documentOpener) checked(ctx context.Context, id, projectID string) (*Document, error) {
	d, err := o.s.store.Get(ctx, strings.TrimSpace(id))
	if err != nil {
		return nil, err
	}
	if d.ProjectID != strings.TrimSpace(projectID) {
		return nil, ErrNotFound
	}
	return d, nil
}

func (o documentOpener) checkedRevision(ctx context.Context, id, projectID, clientID string, expected int64) (*Document, error) {
	d, err := o.s.checked(ctx, id, projectID)
	if err != nil {
		return nil, err
	}
	if d.Revision != expected {
		return nil, ErrRevisionConflict
	}
	if strings.TrimSpace(clientID) == "" {
		return nil, ErrReplicaIdentity
	}
	return d, nil
}

func (o documentOpener) changed(ctx context.Context, d *Document, contentChanged bool) {
	s := o.s
	if s.onChange != nil {
		s.projectWorkspacePresentation(ctx, d)
		s.onChange(ctx, Change{Document: s.withParticipants(ctx, d), ContentChanged: contentChanged})
	}
}
