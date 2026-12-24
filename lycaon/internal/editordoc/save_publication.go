package editordoc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// Save publishes an exact accepted snapshot and deduplicates operation retries.
func (c savePublisher) Save(ctx context.Context, p *project.Project, id, clientID, operationID, sessionID string, turn int, expected int64) (*Document, error) {
	return whenFree(ctx, c.s, func() (*Document, error) {
		return c.save(ctx, p, id, clientID, operationID, sessionID, turn, expected)
	})
}

func (c savePublisher) save(ctx context.Context, p *project.Project, id, clientID, operationID, sessionID string, turn int, expected int64) (*Document, error) {
	s := c.s
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.docLocks.lock(documentLockKey(id))
	defer unlock()
	saver, err := s.personActor(ctx, actorUser, clientID)
	if err != nil {
		return nil, err
	}
	actor := saveActor{Origin: api.SourceChangeOriginUser, PersonID: saver.personID, ClientID: saver.clientID,
		SessionID: strings.TrimSpace(sessionID), Turn: turn}
	replay, err := s.findSaveReplay(ctx, p, id, operationID, actor, expected)
	if err != nil {
		return nil, err
	}
	if replay != nil {
		return s.resumeSave(ctx, p, replay)
	}
	held, err := s.holdDocument(ctx, p, id)
	if err != nil {
		return nil, err
	}
	defer held.release()
	reserved, err := s.store.savePinRevision(ctx, id, actor.ClientID, strings.TrimSpace(operationID))
	if err != nil {
		return nil, err
	}
	if reserved > 0 && reserved != expected {
		return nil, ErrOperationConflict
	}
	d, err := s.documentAt(ctx, held.Document, expected, reserved > 0)
	if err != nil {
		return nil, err
	}
	seen, err := s.baseSeenBy(ctx, held.Document, d)
	if err != nil {
		return nil, err
	}
	var result *Document
	if seen {
		d.onBase(held.Document)
		result, err = s.saveHeld(ctx, p, d, operationID, actor)
	} else {
		// A reservation behind the saved base has nothing left to publish.
		err = ErrRevisionConflict
	}
	if err != nil && reserved > 0 {
		if settleErr := s.settleRejectedReservation(ctx, d, operationID, actor, err); settleErr != nil {
			return nil, settleErr
		}
	}
	return result, err
}

// documentAt is the document with the text its caller saw at revision.
func (c savePublisher) documentAt(ctx context.Context, current *Document, revision int64, reserved bool) (*Document, error) {
	if !reserved {
		seen, err := c.s.textSeenAt(ctx, current, revision)
		if err != nil {
			return nil, err
		}
		if seen && revision == current.Revision {
			at := *current
			return &at, nil
		}
		if seen {
			return c.settledAt(ctx, current, revision)
		}
	}
	return c.pinnedDocument(ctx, current, revision)
}

// settledAt is the current text under the revision its caller saw it at.
func (c savePublisher) settledAt(ctx context.Context, current *Document, revision int64) (*Document, error) {
	at := *current
	if err := c.s.replicaProjection(ctx, &at, nil); err != nil {
		return nil, err
	}
	checkpoint, err := c.s.publicationCheckpoint(ctx, &at)
	if err != nil {
		return nil, err
	}
	at.pinnedCheckpoint, at.Revision = checkpoint, revision
	return &at, nil
}

// saveHeld journals and applies one save of the text in d. The caller holds the
// document and has settled who is saving.
func (c savePublisher) saveHeld(ctx context.Context, p *project.Project, d *Document, operationID string, actor saveActor) (*Document, error) {
	s := c.s
	if err := checkWorkspace(p, d); err != nil {
		return nil, err
	}
	if len(d.CRDTUpdate) == 0 {
		if err := s.replicaProjection(ctx, d, nil); err != nil {
			return nil, err
		}
	}
	m, err := s.prepareSaveMutation(ctx, d, operationID, actor)
	if err != nil {
		return nil, err
	}
	if err := s.store.InsertMutation(ctx, m); err != nil {
		return nil, err
	}
	return s.finishMutation(ctx, p, d, m)
}

// serializeDocumentContent serializes LF-normalized draft text for d. When
// d.MixedEOL is true (the file has mixed line endings and the user has not
// explicitly normalized them), untouched lines preserve their original
// "\r\n" vs "\n" terminators from the authorized preimage on disk. If the
// preimage is unavailable, changed on disk, or cannot be decoded, this fails
// closed instead of silently converting mixed line endings to uniform EOL.
func (s *Service) serializeDocumentContent(ctx context.Context, d *Document, draft string, preimage []byte) (string, error) {
	if !d.MixedEOL {
		return textfile.SerializeEOL(draft, d.EOL), nil
	}
	raw := preimage
	if len(raw) == 0 {
		if d.Absent {
			return "", projectsource.ErrSourceWriteConflict
		}
		root, err := s.liveRootPath(ctx, d.ProjectID, d.BranchID, d.RootID)
		if err != nil {
			return "", fmt.Errorf("mixed-eol preimage root: %w", err)
		}
		parentIdentity, err := s.publicationParent(ctx, root, d)
		if err != nil {
			return "", fmt.Errorf("mixed-eol preimage parent: %w", err)
		}
		read, err := readPublicationPreimage(root, d.Path, parentIdentity)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", projectsource.ErrSourceWriteConflict
			}
			return "", fmt.Errorf("mixed-eol preimage read: %w", err)
		}
		raw = read
	}
	if d.BaseSHA256 != "" && textfile.SHA256(raw) != d.BaseSHA256 {
		return "", projectsource.ErrSourceWriteConflict
	}
	limits := textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes)
	var (
		doc textfile.UntrustedDocument
		err error
	)
	if d.Encoding == textfile.UTF16LE || d.Encoding == textfile.UTF16BE {
		doc, _, err = textfile.OpenAsUTF16WithoutBOM(raw, d.Encoding, limits)
	} else {
		doc, _, err = textfile.Open(raw, limits)
	}
	if err != nil {
		return "", fmt.Errorf("decode mixed-eol preimage: %w", err)
	}
	serialized, _, err := textfile.SerializePreservingMixedEOL(doc.Text(), draft, d.EOL)
	if err != nil {
		if errors.Is(err, textfile.ErrMixedEOLAlignmentUnresolved) {
			return "", projectsource.ErrSourceWriteConflict
		}
		return "", fmt.Errorf("preserve mixed-eol terminators: %w", err)
	}
	return serialized, nil
}

// prepareSaveMutation journals the exact bytes one save will publish. An
// absent document expects no file, so its mutation carries an empty hash.
func (c savePublisher) prepareSaveMutation(ctx context.Context, d *Document, operationID string, actor saveActor) (*Mutation, error) {
	s := c.s
	checkpoint, err := s.publicationCheckpoint(ctx, d)
	if err != nil {
		return nil, err
	}
	head, err := s.store.replicaHead(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	root, err := s.liveRootPath(ctx, d.ProjectID, d.BranchID, d.RootID)
	if err != nil {
		return nil, err
	}
	parentIdentity, err := s.publicationParent(ctx, root, d)
	if err != nil {
		return nil, err
	}
	var before []byte
	expected := d.BaseSHA256
	if d.Absent {
		expected = ""
	} else if before, err = readPublicationPreimage(root, d.Path, parentIdentity); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	content, err := s.serializeDocumentContent(ctx, d, d.Draft, before)
	if err != nil {
		return nil, err
	}
	after, err := textfile.EncodeBounded(content, d.Encoding, textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes))
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	m := &Mutation{ID: strings.TrimSpace(operationID), BranchID: d.BranchID, ClientID: actor.ClientID,
		InputDigest: saveInputDigest(d.ID, d.ProjectID, actor, d.Revision),
		DocumentID:  d.ID, ProjectID: d.ProjectID, FileID: d.FileID,
		RootID: d.RootID, Path: d.Path, ExpectedSHA256: expected,
		AfterSHA256: textfile.SHA256(after), Encoding: d.Encoding, Content: content,
		DraftRevision: d.Revision, EOL: d.EOL, Checkpoint: checkpoint, BeforeCheckpoint: head.PublishedCheckpoint,
		BeforeBytes: before, AfterBytes: after, Status: MutationPrepared,
		SessionID: actor.SessionID, Turn: actor.Turn, CreatedAt: now, UpdatedAt: now,
		Origin: actor.Origin, PersonID: actor.PersonID, ToolCallID: actor.ToolCallID, ToolName: actor.ToolName}
	return m, nil
}

func (c savePublisher) finishMutation(ctx context.Context, p *project.Project, d *Document, m *Mutation) (*Document, error) {
	s := c.s
	if err := checkWorkspace(p, d); err != nil {
		return nil, err
	}
	if m.BranchID != d.BranchID {
		return nil, ErrNotFound
	}
	current, err := s.store.Get(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	d = current
	if m.Status == MutationPrepared {
		if err := s.publishMutation(ctx, p, d, m); err != nil {
			if errors.Is(err, ErrFileUnread) {
				return nil, err
			}
			status := MutationFailed
			if errors.Is(err, projectsource.ErrSourceWriteConflict) {
				status = MutationConflict
			}
			if settleErr := s.settlePublicationFailure(ctx, d, m, status, err); settleErr != nil {
				return nil, errors.Join(err, settleErr)
			}
			return nil, err
		}
		m.Status, m.UpdatedAt = MutationFileApplied, time.Now().UTC()
		if err := s.store.UpdateMutation(ctx, m); err != nil {
			return nil, err
		}
	}
	if m.Status != MutationFileApplied && m.Status != MutationComplete {
		return nil, ErrRevisionConflict
	}
	if m.Status == MutationFileApplied {
		if err := s.commit(ctx, p, d, m); err != nil {
			return nil, err
		}
	}
	return s.mutationResponse(ctx, d, m)
}

// publishMutation lands the journaled bytes: an exclusive create when the
// document expected no file, a guarded replacement otherwise. A save that
// stopped after its write finds the bytes there and does not write again, so
// the journaled text before the change stays what the file held.
func (c savePublisher) publishMutation(ctx context.Context, p *project.Project, d *Document, m *Mutation) error {
	if c.s.beforePublish != nil {
		c.s.beforePublish(ctx, d, m)
	}
	applied, err := c.s.publicationApplied(ctx, d, m)
	if err != nil || applied {
		return err
	}
	liveP := p
	if c.s.roots != nil {
		resolved, err := c.s.projectBranch(ctx, d.ProjectID, d.BranchID)
		if err != nil {
			return err
		}
		liveP = resolved
	}
	if err := checkWorkspace(liveP, d); err != nil {
		return err
	}
	identity, err := c.s.publicationParent(ctx, rootPath(liveP, m.RootID), d)
	if err != nil {
		return err
	}
	req := projectsource.SourceWriteRequest{Path: m.Path, RootID: m.RootID, Content: m.Content, Encoding: m.Encoding, BaseSHA256: m.ExpectedSHA256, OutsideParentIdentity: identity}
	liveP = documentProject(liveP, m.RootID)
	if m.Creates() {
		_, err = projectsource.ApplySourceWriteCreate(liveP, req)
	} else {
		_, err = projectsource.ApplySourceWriteCAS(ctx, liveP, req)
	}
	if err == nil && c.s.afterPublish != nil {
		err = c.s.afterPublish()
	}
	if err != nil {
		// The write can fail after its bytes are in place.
		applied, readErr := c.s.publicationApplied(ctx, d, m)
		if applied {
			return nil
		}
		if errors.Is(readErr, ErrFileUnread) {
			return errors.Join(err, readErr)
		}
	}
	return err
}

// ErrFileUnread is no answer from the disk: the save stays pending, and the text
// in the draft, until the file can be read.
var ErrFileUnread = errors.New("the saved file cannot be read")

// UnreadFile names the file that gave no answer.
type UnreadFile struct {
	RootID, Path string
	Cause        error
}

func (e *UnreadFile) Error() string   { return ErrFileUnread.Error() + ": " + e.Cause.Error() }
func (e *UnreadFile) Unwrap() []error { return []error{ErrFileUnread, e.Cause} }

// publicationApplied asks the disk whether the journaled bytes are at the
// document's path. A file that is neither those bytes nor the ones the save
// expects, a part of them included, is a conflict.
func (c savePublisher) publicationApplied(ctx context.Context, d *Document, m *Mutation) (bool, error) {
	if d.Path != m.Path || d.RootID != m.RootID {
		return false, projectsource.ErrSourceWriteConflict
	}
	root, err := c.s.liveRootPath(ctx, m.ProjectID, m.BranchID, m.RootID)
	if err != nil {
		return false, err
	}
	identity, err := c.s.publicationParent(ctx, root, d)
	if err != nil {
		return false, err
	}
	raw, err := readPublicationPreimage(root, m.Path, identity)
	current := ""
	switch {
	case err == nil:
		current = textfile.SHA256(raw)
	case errors.Is(err, fs.ErrNotExist) && m.Creates():
	case errors.Is(err, fs.ErrNotExist):
		return false, projectsource.ErrSourceNotFound
	case unreadableFile(err):
		return false, &UnreadFile{RootID: m.RootID, Path: m.Path, Cause: err}
	default:
		return false, err
	}
	switch current {
	case m.AfterSHA256:
		return true, nil
	case m.ExpectedSHA256:
		return false, nil
	}
	return false, projectsource.ErrSourceWriteConflict
}

// unreadableFile separates a file the system fails to read from a path that
// holds something other than a file.
func unreadableFile(err error) bool {
	var failure syscall.Errno
	return errors.As(err, &failure) && !errors.Is(failure, syscall.EISDIR) && !errors.Is(failure, syscall.ENOTDIR) && !errors.Is(failure, syscall.ELOOP)
}

// Creates reports a publication that expects no file at its path.
func (m *Mutation) Creates() bool { return m.ExpectedSHA256 == "" }

// commit atomically records attribution, events, document state, and completion.
func (c saveCommitter) commit(ctx context.Context, p *project.Project, d *Document, m *Mutation) error {
	s := c.s
	if err := s.replicaProjection(ctx, d, nil); err != nil {
		return err
	}
	next := *d
	next.replicaCommit = nil
	next.PublishedRevision = m.DraftRevision
	next.publishedCheckpoint = m.Checkpoint
	next.BaseContent, next.BaseSHA256 = strings.ReplaceAll(m.Content, "\r\n", "\n"), m.AfterSHA256
	next.SizeBytes = int64(len(m.AfterBytes))
	savedMixed := textfile.HasMixedEOL(m.Content)
	next.BaseEOL, next.BaseMixedEOL = m.EOL, savedMixed
	applied, diskErr := s.publicationApplied(ctx, d, m)
	if errors.Is(diskErr, ErrFileUnread) {
		return diskErr
	}
	next.Diverged = diskErr != nil || !applied
	next.Absent = false
	if d.Revision == m.DraftRevision {
		next.MixedEOL = savedMixed
	}
	next.Dirty = next.Draft != next.BaseContent || next.EOL != next.BaseEOL || next.MixedEOL != next.BaseMixedEOL
	// The saved draft resolves the pending agent edit.
	next.HeldAgentVersionID = ""
	next.Revision++
	next.UpdatedAt = time.Now().UTC()
	done := *m
	done.Checkpoint = nil
	done.BeforeCheckpoint = nil
	done.Status, done.Error, done.Content, done.BeforeBytes, done.AfterBytes = MutationComplete, "", "", nil, nil
	done.UpdatedAt = time.Now().UTC()
	op := api.SourceChangeOpWrite
	if m.Creates() {
		op = api.SourceChangeOpCreate
	}
	change := sourcefeed.Change{
		ProjectID: d.ProjectID, WorkspaceID: p.WorkspaceID(), WorkspaceKind: api.SourceWorkspaceKindProject,
		RootID: d.RootID, Path: d.Path, Op: op, Origin: m.Origin,
		SessionID: m.SessionID, Turn: m.Turn, ToolCallID: m.ToolCallID, AfterSHA256: m.AfterSHA256,
		AbsPath: filepath.Join(rootPath(p, d.RootID), filepath.FromSlash(d.Path)),
	}
	var delivery *sourcefeed.StagedDelivery
	textAfter, err := s.publicationTextState(ctx, d, m.Checkpoint)
	if err != nil {
		return err
	}
	if textAfter != nil {
		textAfter.Revision = m.DraftRevision
	}
	record := sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: m.RootID, Path: m.Path, EntryKind: sourceledger.EntryKindFile},
		TextAfter:      textAfter,
		ProjectID:      m.ProjectID, BranchID: d.BranchID, FileID: d.FileID,
		Op: op, Origin: m.Origin, PersonID: m.PersonID,
		SessionID: m.SessionID, Turn: m.Turn, OperationID: m.ID,
		ToolCallID: m.ToolCallID, ToolName: m.ToolName,
		AfterSHA256: m.AfterSHA256, After: m.AfterBytes, AfterSize: int64(len(m.AfterBytes))}
	if m.Creates() {
		// A recreated path is a new file to the ledger.
		record.FileID = ""
	} else {
		textBefore, err := s.publicationTextState(ctx, d, m.BeforeCheckpoint)
		if err != nil {
			return err
		}
		if textBefore != nil {
			textBefore.Revision = d.PublishedRevision
		}
		record.TextBefore = textBefore
		record.Before, record.BeforeSize = m.BeforeBytes, int64(len(m.BeforeBytes))
	}
	prepared, err := s.ledger.Prepare(ctx, []sourceledger.RecordInput{record})
	if err != nil {
		return err
	}
	defer prepared.Close()
	err = s.store.Tx(ctx, func(tx *sql.Tx) error {
		tracked, err := prepared.CommitTx(ctx, tx)
		if err != nil {
			return err
		}
		if tracked.FileID != "" {
			next.FileID = tracked.FileID
		}
		delivery, err = sourcefeed.EmitTx(ctx, tx, change)
		if err != nil {
			return err
		}
		if err := s.store.UpdateCASTx(ctx, tx, &next, d.Revision); err != nil {
			return err
		}
		response := s.withParticipants(ctx, &next)
		responseJSON, err := json.Marshal(response)
		if err != nil {
			return err
		}
		done.ResponseJSON = string(responseJSON)
		return s.store.UpdateMutationTx(ctx, tx, &done)
	})
	if err != nil {
		return err
	}
	*m = done
	*d = next
	delivery.DeliverCommitted()
	s.changed(ctx, d, false)
	return nil
}
