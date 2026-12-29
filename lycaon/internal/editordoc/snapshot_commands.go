package editordoc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/textfile"
)

type DocumentCommand struct {
	HistoryVector    []byte
	SessionID        string
	Turn             int
	ClientID         string
	OperationID      string
	ExpectedRevision int64
}

type SnapshotReplacement struct {
	DocumentCommand
	Content  string
	EOL      string
	MixedEOL bool
}

func commandDigest(action string, input any) (string, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return action + ":" + hex.EncodeToString(digest[:]), nil
}

// commandDigests computes the canonical receipt digest (excluding server-derived Turn)
// and, when turn != 0, the exact pre-fix legacy digest that included Turn. Because
// editor_replica_receipts has no stored turn column, legacy matching only replays
// exact same-turn retries and fails closed on cross-turn retries of pre-fix receipts.
func commandDigests(action string, canonical, original any, turn int) (digest, legacyDigest string, err error) {
	digest, err = commandDigest(action, canonical)
	if err != nil {
		return "", "", err
	}
	if turn != 0 {
		legacyDigest, err = commandDigest(action, original)
		if err != nil {
			return "", "", err
		}
	}
	return digest, legacyDigest, nil
}

func matchesReceiptDigest(stored, canonical, legacy string) bool {
	return stored == canonical || (legacy != "" && stored == legacy)
}

func (c saveCommitter) checkedSnapshotCommand(ctx context.Context, id, projectID string, in DocumentCommand, digest, legacyDigest string) (*Document, bool, error) {
	s := c.s
	if _, err := uuid.Parse(in.OperationID); err != nil {
		return nil, false, ErrOperationConflict
	}
	d, err := s.checked(ctx, id, projectID)
	if err != nil {
		return nil, false, err
	}
	receipt, err := s.store.replicaReceipt(ctx, id, in.OperationID)
	if err == nil {
		if !matchesReceiptDigest(receipt.InputDigest, digest, legacyDigest) {
			return nil, false, ErrOperationConflict
		}
		if err := s.replicaProjection(ctx, d, nil); err != nil {
			return nil, false, err
		}
		d.CommandHistory = receipt.CommandHistory
		return s.withParticipants(ctx, d), true, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	d, err = s.checkedRevision(ctx, id, projectID, in.ClientID, in.ExpectedRevision)
	return d, false, err
}

func (c saveCommitter) commitSnapshotCommand(ctx context.Context, d *Document, previous int64, kind string, in DocumentCommand, digest string) error {
	s := c.s
	d.authorship = authorshipContext{sessionID: in.SessionID, turn: in.Turn}
	d.historyVector = in.HistoryVector
	actor := textActor{kind: kind, clientID: strings.TrimSpace(in.ClientID)}
	if kind != actorExternal {
		var err error
		if actor, err = s.personActor(ctx, kind, in.ClientID); err != nil {
			return err
		}
	}
	if err := s.prepareTextTransition(ctx, d, previous, actor, in.OperationID); err != nil {
		s.recoverHistoryCapacity(ctx, d.ID, err)
		return err
	}
	if kind == actorExternal {
		checkpoint, err := s.publicationCheckpoint(ctx, d)
		if err != nil {
			return err
		}
		d.publishedCheckpoint = checkpoint
		d.PublishedRevision = d.Revision
	}
	d.replicaCommit.inputDigest = digest
	return s.store.UpdateCAS(ctx, d, previous)
}

func (c *SnapshotService) ReplaceSnapshot(ctx context.Context, id, projectID string, in SnapshotReplacement) (*Document, error) {
	s := c.s
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.docLocks.lock(documentLockKey(id))
	defer unlock()
	// User affiliation turn is server-derived at admission; a retry may arrive in a later turn.
	canonical := in
	canonical.Turn = 0
	digest, legacyDigest, err := commandDigests("replace", canonical, in, in.Turn)
	if err != nil {
		return nil, err
	}
	d, replayed, err := s.checkedSnapshotCommand(ctx, id, projectID, in.DocumentCommand, digest, legacyDigest)
	if err != nil || replayed {
		return d, err
	}
	if in.EOL != "lf" && in.EOL != "crlf" {
		return nil, ErrInvalidEOL
	}
	limits := textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes)
	if int64(len(in.Content)) > limits.MaxTextBytes {
		return nil, textfile.ErrTextTooLarge
	}
	draft := strings.ReplaceAll(in.Content, "\r\n", "\n")
	if _, err := textfile.EncodeBounded(textfile.SerializeEOL(draft, in.EOL), d.Encoding, limits); err != nil {
		return nil, err
	}
	previous := d.Revision
	d.Draft, d.EOL, d.MixedEOL = draft, in.EOL, in.MixedEOL
	d.Dirty = d.Draft != d.BaseContent || d.EOL != d.BaseEOL || d.MixedEOL != d.BaseMixedEOL
	d.Revision++
	d.UpdatedAt = time.Now().UTC()
	if err := s.commitSnapshotCommand(ctx, d, previous, actorUser, in.DocumentCommand, digest); err != nil {
		return nil, err
	}
	s.changed(ctx, d, true)
	return s.withParticipants(ctx, d), nil
}

func (c *SnapshotService) Discard(ctx context.Context, id, projectID string, in DocumentCommand) (*Document, error) {
	s := c.s
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.docLocks.lock(documentLockKey(id))
	defer unlock()
	canonical := in
	canonical.Turn = 0
	digest, legacyDigest, err := commandDigests("discard", canonical, in, in.Turn)
	if err != nil {
		return nil, err
	}
	d, replayed, err := s.checkedSnapshotCommand(ctx, id, projectID, in, digest, legacyDigest)
	if err != nil || replayed {
		return d, err
	}
	previous := d.Revision
	d.Draft, d.EOL, d.MixedEOL = d.BaseContent, d.BaseEOL, d.BaseMixedEOL
	d.Dirty = false
	// Clearing the draft reference preserves the held edit in version history.
	d.HeldAgentVersionID = ""
	d.Revision++
	d.UpdatedAt = time.Now().UTC()
	if err := s.commitSnapshotCommand(ctx, d, previous, actorRestore, in, digest); err != nil {
		return nil, err
	}
	s.changed(ctx, d, true)
	return s.withParticipants(ctx, d), nil
}

func (c *SnapshotService) Reload(ctx context.Context, p *project.Project, id string, in DocumentCommand) (*Document, error) {
	s := c.s
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.docLocks.lock(documentLockKey(id))
	defer unlock()
	canonical := in
	canonical.Turn = 0
	digest, legacyDigest, err := commandDigests("reload", canonical, in, in.Turn)
	if err != nil {
		return nil, err
	}
	d, replayed, err := s.checkedSnapshotCommand(ctx, id, p.ID, in, digest, legacyDigest)
	if err != nil || replayed {
		return d, err
	}
	read, err := readDocumentSource(p, d)
	if err != nil {
		return nil, err
	}
	if err := validateEditableSource(read); err != nil {
		return nil, err
	}
	content, eol, mixed := normalizeEOL(read.Content)
	previous := d.Revision
	d.Draft, d.BaseContent, d.BaseSHA256, d.Encoding = content, content, read.SHA256, read.Encoding
	d.SizeBytes = read.SizeBytes
	d.EOL, d.BaseEOL, d.MixedEOL, d.BaseMixedEOL = eol, eol, mixed, mixed
	d.Dirty, d.Diverged = false, false
	// The file replaces the draft; the held edit stays in version history.
	d.HeldAgentVersionID = ""
	d.Revision++
	d.UpdatedAt = time.Now().UTC()
	if err := s.commitSnapshotCommand(ctx, d, previous, actorExternal, in, digest); err != nil {
		return nil, err
	}
	s.changed(ctx, d, true)
	return s.withParticipants(ctx, d), nil
}
