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
	current, err := s.checked(ctx, id, p.ID)
	if err != nil {
		return nil, err
	}
	reserved, err := s.store.savePinRevision(ctx, id, actor.ClientID, strings.TrimSpace(operationID))
	if err != nil {
		return nil, err
	}
	if reserved > 0 && reserved != expected {
		return nil, ErrOperationConflict
	}
	d := current
	if reserved > 0 || current.Revision != expected {
		d, err = s.pinnedDocument(ctx, current, expected)
		if err != nil {
			return nil, err
		}
		// A reservation behind the saved base has nothing left to publish.
		if d.BaseSHA256 != current.BaseSHA256 || d.Absent != current.Absent {
			err := ErrRevisionConflict
			if reserved > 0 {
				if settleErr := s.settleRejectedReservation(ctx, d, operationID, actor, err); settleErr != nil {
					return nil, settleErr
				}
			}
			return nil, err
		}
	}
	result, err := s.saveLocked(ctx, p, d, operationID, actor)
	if err != nil && reserved > 0 {
		if settleErr := s.settleRejectedReservation(ctx, d, operationID, actor, err); settleErr != nil {
			return nil, settleErr
		}
	}
	return result, err
}

// saveLocked journals and applies one save of the document's current draft.
// The caller holds the document lock and has settled who is saving.
func (c savePublisher) saveLocked(ctx context.Context, p *project.Project, d *Document, operationID string, actor saveActor) (*Document, error) {
	s := c.s
	if err := checkWorkspace(p, d); err != nil {
		return nil, err
	}
	release, err := s.reserveDocumentSource(ctx, p, d)
	if err != nil {
		return nil, err
	}
	defer release()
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
// In a rewrite too large to align, an ending can be guessed. A deleted file has
// no line endings left to preserve, so its text gets one.
func (s *Service) serializeDocumentContent(ctx context.Context, d *Document, draft string, preimage []byte) (content string, guessed bool, err error) {
	if !d.MixedEOL || d.Absent {
		return textfile.SerializeEOL(draft, d.EOL), false, nil
	}
	raw := preimage
	if len(raw) == 0 {
		root, err := s.liveRootPath(ctx, d.ProjectID, d.BranchID, d.RootID)
		if err != nil {
			return "", false, fmt.Errorf("mixed-eol preimage root: %w", err)
		}
		parentIdentity, err := s.publicationParent(ctx, root, d)
		if err != nil {
			return "", false, fmt.Errorf("mixed-eol preimage parent: %w", err)
		}
		read, err := readPublicationPreimage(root, d.Path, parentIdentity)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", false, projectsource.ErrSourceWriteConflict
			}
			return "", false, fmt.Errorf("mixed-eol preimage read: %w", err)
		}
		raw = read
	}
	if d.BaseSHA256 != "" && textfile.SHA256(raw) != d.BaseSHA256 {
		return "", false, projectsource.ErrSourceWriteConflict
	}
	limits := textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes)
	var doc textfile.UntrustedDocument
	if d.Encoding == textfile.UTF16LE || d.Encoding == textfile.UTF16BE {
		doc, _, err = textfile.OpenAsUTF16WithoutBOM(raw, d.Encoding, limits)
	} else {
		doc, _, err = textfile.Open(raw, limits)
	}
	if err != nil {
		return "", false, fmt.Errorf("decode mixed-eol preimage: %w", err)
	}
	content, guessed = textfile.SerializePreservingMixedEOL(doc.Text(), draft, d.EOL)
	return content, guessed, nil
}

// prepareSaveMutation journals the exact bytes one save will publish. An
// absent document expects no file, so its mutation carries an empty hash.
func (c savePublisher) prepareSaveMutation(ctx context.Context, d *Document, operationID string, actor saveActor) (*Mutation, error) {
	return c.prepareMutation(ctx, d, operationID, actor, func(before []byte) (fileText, error) { return c.s.documentFileText(ctx, d, d.Draft, before) })
}

// prepareMutation journals the file that text makes from the present bytes.
func (c savePublisher) prepareMutation(ctx context.Context, d *Document, operationID string, actor saveActor, text func(before []byte) (fileText, error)) (*Mutation, error) {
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
	file, err := text(before)
	if err != nil {
		return nil, err
	}
	after, err := file.bytes()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	m := &Mutation{ID: strings.TrimSpace(operationID), BranchID: d.BranchID, ClientID: actor.ClientID,
		InputDigest: saveInputDigest(d.ID, d.ProjectID, actor, d.Revision),
		DocumentID:  d.ID, ProjectID: d.ProjectID, FileID: d.FileID,
		RootID: d.RootID, Path: d.Path, ExpectedSHA256: expected,
		AfterSHA256: textfile.SHA256(after), Encoding: file.encoding, Content: file.content,
		DraftRevision: d.Revision, EOL: file.eol, Checkpoint: checkpoint, BeforeCheckpoint: head.PublishedCheckpoint,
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
		result, err := s.publishMutation(ctx, p, d, m)
		if err != nil {
			status := MutationFailed
			if errors.Is(err, projectsource.ErrSourceWriteConflict) {
				status = MutationConflict
			}
			if settleErr := s.settlePublicationFailure(ctx, d, m, status, err); settleErr != nil {
				return nil, errors.Join(err, settleErr)
			}
			return nil, err
		}
		m.AfterSHA256, m.BeforeBytes, m.AfterBytes = result.SHA256, result.Before, result.After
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
// document expected no file, a guarded replacement otherwise.
func (c savePublisher) publishMutation(ctx context.Context, p *project.Project, d *Document, m *Mutation) (*projectsource.SourceWriteResult, error) {
	if c.s.beforePublish != nil {
		c.s.beforePublish(ctx, d, m)
	}
	if d.Path != m.Path || d.RootID != m.RootID {
		return nil, projectsource.ErrSourceWriteConflict
	}
	liveP := p
	if c.s.roots != nil {
		resolved, err := c.s.projectBranch(ctx, d.ProjectID, d.BranchID)
		if err != nil {
			return nil, err
		}
		liveP = resolved
	}
	if err := checkWorkspace(liveP, d); err != nil {
		return nil, err
	}
	identity, err := c.s.publicationParent(ctx, rootPath(liveP, m.RootID), d)
	if err != nil {
		return nil, err
	}
	req := projectsource.SourceWriteRequest{Path: m.Path, RootID: m.RootID, Content: m.Content, Encoding: m.Encoding, FromEncoding: d.Encoding, BaseSHA256: m.ExpectedSHA256, OutsideParentIdentity: identity}
	liveP = documentProject(liveP, m.RootID)
	if m.Creates() {
		return projectsource.ApplySourceWriteCreate(liveP, req)
	}
	return projectsource.ApplySourceWriteCAS(ctx, liveP, req)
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
	next.SizeBytes, next.Encoding = int64(len(m.AfterBytes)), m.Encoding
	savedMixed := textfile.HasMixedEOL(m.Content)
	next.BaseEOL, next.BaseMixedEOL = m.EOL, savedMixed
	next.Diverged = !s.mutationMatchesDisk(ctx, m)
	next.Absent = false
	// Line endings come with the file, like its encoding, unless the person
	// chose others and has not saved them. A person's own save has that choice.
	unchosen := m.Origin == api.SourceChangeOriginAgent && d.EOL == d.BaseEOL && d.MixedEOL == d.BaseMixedEOL
	if d.Revision == m.DraftRevision || unchosen {
		next.EOL, next.MixedEOL = m.EOL, savedMixed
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
