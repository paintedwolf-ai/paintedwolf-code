package editordoc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	storedb "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
)

// AgentEdit applies changes anchored in a pinned revision to the current draft.
type AgentEdit struct {
	ProjectID        string
	DocumentID       string
	ExpectedRevision int64
	ReviewedRevision int64
	Content          string
	// Encoding makes Content the finished text of the file: it lands in this
	// encoding with its own line endings, and the document takes over both.
	// Empty keeps the document's.
	Encoding    string `json:",omitempty"`
	OperationID string
	SessionID   string
	Turn        int
	ToolCallID  string
	ToolName    string
	// Pin anchors the edit and checks for external changes.
	Pin *ExecutionPin `json:",omitempty"`
}

// An edit held against an externally changed file stays dirty and diverged.
type AgentEditResult struct {
	PublicationError error
	Document         *Document
	Saved            bool
	// HeldVersionID addresses the retained state holding an unsaved edit.
	HeldVersionID string
	// Replayed reports that OperationID matched an existing durable receipt
	// and did not apply a new edit.
	Replayed bool
	// CommittedRevision is the document revision produced by OperationID itself,
	// even when Document reflects later intervening edits on replay.
	CommittedRevision int64
	// CommittedSHA256 identifies the file saved by this operation when known.
	CommittedSHA256 string
	// Remainder is the aside path where the earlier version stayed on disk when
	// the save landed but the final unlink failed.
	Remainder string
}

// OpenText opens editable source into the shared document, including unsaved
// edits. A deleted path is the document only while a draft is held for it.
func (s *Service) OpenText(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (*Document, bool, error) {
	if s == nil || s.store == nil {
		return nil, false, nil
	}
	p, err := s.projectBranch(ctx, projectID, branch)
	if err != nil {
		return nil, false, err
	}
	return s.OpenProjectText(ctx, p, rootID, path)
}

// OpenProjectText reads editable text in an already resolved checkout.
func (s *Service) OpenProjectText(ctx context.Context, p *project.Project, rootID, path string) (*Document, bool, error) {
	snapshot, err := s.ResolveSourceSnapshot(ctx, p, projectsource.SourceReadRequest{Path: path, RootID: rootID}, AdmitEditable)
	if errors.Is(err, projectsource.ErrSourceNotFound) || errors.Is(err, projectsource.ErrSourceBinary) || errors.Is(err, projectsource.ErrSourceUnsupportedEncoding) || errors.Is(err, projectsource.ErrSourceWriteTooLarge) || errors.Is(err, ErrReadOnly) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	d := snapshot.Document
	if d == nil || (d.Absent && !d.holdsUnsavedText()) {
		return nil, false, nil
	}
	return d, true, nil
}

// UnsavedText returns the document at path while its draft differs from the
// file. It only reads, inside ctx's statement snapshot when one is active, so
// a document without unsaved edits is left to the file itself.
func (s *Service) UnsavedText(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (*Document, bool, error) {
	if s == nil || s.store == nil {
		return nil, false, nil
	}
	p, err := s.projectBranch(ctx, projectID, branch)
	if err != nil {
		return nil, false, err
	}
	d, err := s.store.getUnsaved(ctx, p.ID, p.BranchForRoot(rootID), rootID, path)
	if errors.Is(err, ErrNotFound) {
		return nil, false, nil
	}
	return d, err == nil, err
}

// DirtyRootDraft is a bounded root-scoped projection of one dirty editor buffer.
type DirtyRootDraft struct {
	Path  string
	Draft string
}

// DirtyRootDrafts holds materialized dirty drafts within budget alongside the
// exact paths of dirty drafts omitted by row, per-document byte, or total
// materialized byte caps so callers never fall back to stale on-disk bytes.
type DirtyRootDrafts struct {
	Drafts       []DirtyRootDraft
	OmittedPaths []string
}

// DirtyDraftsForRoot returns dirty drafts for a single (projectID, branch,
// rootID) from one coherent read transaction: first selecting lightweight
// (id, path, byte_length) metadata to enforce maxDocs, maxDocBytes, and
// maxTotalBytes without fetching omitted draft text, then materializing draft
// bytes ONLY for admitted IDs.
func (s *Service) DirtyDraftsForRoot(ctx context.Context, projectID string, branch sourcebranch.ID, rootID string, maxDocs int, maxDocBytes, maxTotalBytes int64) (DirtyRootDrafts, error) {
	if s == nil || s.store == nil {
		return DirtyRootDrafts{}, nil
	}
	rootID = strings.TrimSpace(rootID)
	if rootID == "" {
		return DirtyRootDrafts{}, nil
	}
	p, err := s.projectBranch(ctx, strings.TrimSpace(projectID), branch)
	if err != nil {
		return DirtyRootDrafts{}, err
	}
	targetBranch := p.BranchForRoot(rootID)
	var tx *sql.Tx
	if reader, ok := s.store.db.(storedb.ReadHandle); ok {
		tx, err = reader.BeginReadTx(ctx)
	} else {
		tx, err = s.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	}
	if err != nil {
		return DirtyRootDrafts{}, err
	}
	defer func() { _ = tx.Rollback() }()

	metaRows, err := tx.QueryContext(ctx,
		`SELECT id, path, length(CAST(draft AS BLOB)) FROM editor_documents WHERE project_id = ? AND branch_id = ? AND root_id = ? AND `+storedb.UnsavedEditorText+` ORDER BY path, id`, // #nosec G202 -- a fixed condition
		p.ID, targetBranch, rootID,
	)
	if err != nil {
		return DirtyRootDrafts{}, err
	}
	defer func() { _ = metaRows.Close() }()
	var (
		out         DirtyRootDrafts
		admittedIDs []string
		totalBytes  int64
	)
	for metaRows.Next() {
		var (
			id       string
			rel      string
			docBytes int64
		)
		if err := metaRows.Scan(&id, &rel, &docBytes); err != nil {
			_ = metaRows.Close()
			return DirtyRootDrafts{}, err
		}
		if !s.store.memory {
			docBytes = editorPlainBytes(docBytes)
		}
		overDocs := maxDocs > 0 && len(admittedIDs) >= maxDocs
		overDocBytes := maxDocBytes > 0 && docBytes > maxDocBytes
		overTotalBytes := maxTotalBytes > 0 && totalBytes+docBytes > maxTotalBytes
		if docBytes < 0 || overDocs || overDocBytes || overTotalBytes {
			out.OmittedPaths = append(out.OmittedPaths, rel)
			continue
		}
		totalBytes += docBytes
		admittedIDs = append(admittedIDs, id)
	}
	if err := metaRows.Err(); err != nil {
		_ = metaRows.Close()
		return DirtyRootDrafts{}, err
	}
	_ = metaRows.Close()

	if len(admittedIDs) == 0 {
		return out, nil
	}
	ids, err := json.Marshal(admittedIDs)
	if err != nil {
		return DirtyRootDrafts{}, err
	}
	draftRows, err := tx.QueryContext(ctx,
		`SELECT id, path, draft FROM editor_documents WHERE id IN (SELECT value FROM json_each(?)) ORDER BY path, id`,
		string(ids),
	)
	if err != nil {
		return DirtyRootDrafts{}, err
	}
	defer func() { _ = draftRows.Close() }()
	out.Drafts = make([]DirtyRootDraft, 0, len(admittedIDs))
	for draftRows.Next() {
		var id string
		var item DirtyRootDraft
		if err := draftRows.Scan(&id, &item.Path, s.store.text(ctx, &id, "draft", &item.Draft)); err != nil {
			if errors.Is(err, ErrRecoveryUnavailable) {
				out.OmittedPaths = append(out.OmittedPaths, item.Path)
				continue
			}
			return DirtyRootDrafts{}, err
		}
		out.Drafts = append(out.Drafts, item)
	}
	if err := draftRows.Err(); err != nil {
		return DirtyRootDrafts{}, err
	}
	return out, nil
}

// DirtyDocuments lists the unsaved texts an agent reads instead of a file,
// including deleted ones. A diverged document's file is read as it is.
func (s *Service) DirtyDocuments(ctx context.Context, projectID string, branch sourcebranch.ID) ([]*Document, error) {
	if s == nil || s.store == nil {
		return nil, nil
	}
	p, err := s.projectBranch(ctx, strings.TrimSpace(projectID), branch)
	if err != nil {
		return nil, err
	}
	documents, err := s.store.queryDocuments(ctx, `SELECT `+documentColumns+` FROM editor_documents WHERE project_id=? AND diverged=0 AND `+storedb.UnsavedEditorText+` ORDER BY path,id`, p.ID)
	if err != nil {
		return nil, err
	}
	result := make([]*Document, 0)
	for _, d := range documents {
		if d.BranchID == p.BranchForRoot(d.RootID) {
			result = append(result, d)
		}
	}
	return result, nil
}

// ApplyAgentEdit accepts an anchored edit and journals its publication. A
// failed publication of an accepted edit is the result's PublicationError.
func (a *AgentService) ApplyAgentEdit(ctx context.Context, in AgentEdit) (*AgentEditResult, error) {
	results, err := a.s.ApplyAgentEdits(ctx, []AgentEdit{in})
	if err != nil {
		return nil, err
	}
	return results[0], nil
}

// prepareRetainedAgentEdit publishes accepted bytes before document commit.
func (b agentBatchPlanner) prepareRetainedAgentEdit(ctx context.Context, d *Document, in AgentEdit) (sourceledger.PreparedHeldEdit, error) {
	file, err := b.s.draftFileText(ctx, d)
	if err != nil {
		return nil, err
	}
	encoded, err := file.bytes()
	if err != nil {
		return nil, err
	}
	return b.s.ledger.PrepareHeldEdit(ctx, sourceledger.HeldEdit{
		BranchID:  d.BranchID,
		ProjectID: d.ProjectID, FileID: d.FileID, RootID: d.RootID, Path: d.Path,
		Content: encoded, SHA256: textfile.SHA256(encoded), Size: int64(len(encoded)),
		SessionID: strings.TrimSpace(in.SessionID), Turn: in.Turn, ToolCallID: strings.TrimSpace(in.ToolCallID), ToolName: strings.TrimSpace(in.ToolName), TS: d.UpdatedAt,
	})
}
