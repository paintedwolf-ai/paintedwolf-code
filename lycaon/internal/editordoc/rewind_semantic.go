package editordoc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResolveSourceRewind applies retained CRDT inverses to a clone, preserving later edits.
func (r *RewindService) ResolveSourceRewind(ctx context.Context, p *project.Project, sessionID string, anchors []string, plan *sourceledger.RewindPlan) error {
	s := r.s
	s.ops.RLock()
	defer s.ops.RUnlock()
	ledger := s.history
	if ledger == nil {
		return nil
	}
	held, err := s.activeHeldRewindIssues(ctx, p, sessionID, anchors)
	if err != nil {
		return err
	}
	plan.Issues = append(plan.Issues, held...)
	docs, err := s.store.ListProject(ctx, p.ID, "")
	if err != nil {
		return err
	}
	for i := range plan.Files {
		file := &plan.Files[i]
		if file.Expected.State != api.SourceVersionStateContent || file.Target.State != api.SourceVersionStateContent || file.Expected.Path != file.Target.Path {
			continue
		}
		needsSemantic := false
		for _, issue := range plan.Issues {
			if issue.RootID == file.Expected.RootID && issue.Path == file.Expected.Path && semanticRewindIssue(issue.Code) {
				needsSemantic = true
			}
		}
		if !needsSemantic {
			continue
		}
		for _, d := range docs {
			if d.FileID != file.FileID || d.BranchID != file.BranchID || !d.IsItsFile() {
				continue
			}
			unlock := s.docLocks.lock(documentLockKey(d.ID))
			current, err := s.store.Get(ctx, d.ID)
			if err != nil {
				unlock()
				return err
			}
			head, err := ledger.ResolveHeadByFile(ctx, p.ID, file.BranchID, file.FileID)
			if err != nil {
				unlock()
				return err
			}
			version, err := ledger.ReadRestorableVersion(ctx, p.ID, head.VersionID)
			if err != nil {
				unlock()
				return err
			}
			if !current.IsItsFile() || current.BaseSHA256 != version.SHA256 {
				unlock()
				continue
			}
			target, err := s.semanticRewindContent(ctx, current, sessionID, anchors, file, version)
			unlock()
			if err != nil {
				return err
			}
			if target == nil {
				continue
			}
			file.Expected = version
			file.Target.Content = target.content
			file.DocumentCheckpoint = target.checkpoint
			file.Target.SHA256 = textfile.SHA256(target.content)
			file.DocumentID = current.ID
			file.DocumentRevision = current.Revision
			kept := plan.Issues[:0]
			for _, issue := range plan.Issues {
				if issue.RootID == file.Expected.RootID && issue.Path == file.Expected.Path && semanticRewindIssue(issue.Code) {
					continue
				}
				kept = append(kept, issue)
			}
			plan.Issues = kept
			break
		}
	}
	return nil
}

// Held agent text has a retained version but no working-file effect. The
// current document pointer scopes the blocker to an unpublished version.
func (s *Service) activeHeldRewindIssues(ctx context.Context, p *project.Project, sessionID string, anchors []string) ([]sourceledger.RewindIssue, error) {
	encoded, err := json.Marshal(anchors)
	if err != nil {
		return nil, err
	}
	rows, err := s.store.db.QueryContext(ctx, `WITH selected AS (
	  SELECT session_id, turn FROM session_source_turns
	  WHERE session_id=? AND opening_message_id IN (SELECT value FROM json_each(?))
	)
	SELECT d.root_id, d.path, d.branch_id FROM editor_documents d
	JOIN source_versions v ON v.id=d.held_agent_version_id AND v.project_id=d.project_id
	  AND v.file_id=d.file_id AND v.branch_id=d.branch_id AND v.root_id=d.root_id
	JOIN source_operations o ON o.id=v.operation_id AND o.project_id=d.project_id AND o.branch_id=d.branch_id
	JOIN selected t ON t.session_id=o.session_id AND t.turn=o.turn
	WHERE d.project_id=? AND d.dirty=1 AND d.held_agent_version_id<>'' AND v.landing=?
	  AND o.origin='agent' AND o.cause=?
	ORDER BY d.root_id,d.path`, sessionID, string(encoded), p.ID, sourceledger.LandingEditorDocument, sourceledger.CauseAgentEditHeld)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var issues []sourceledger.RewindIssue
	for rows.Next() {
		var issue sourceledger.RewindIssue
		var branch sourcebranch.ID
		if err := rows.Scan(&issue.RootID, &issue.Path, &branch); err != nil {
			return nil, err
		}
		if branch.IsWorker() || branch != p.BranchForRoot(issue.RootID) {
			continue
		}
		issue.Code = "unsaved_agent_change"
		issues = append(issues, issue)
	}
	return issues, rows.Err()
}

func semanticRewindIssue(code string) bool {
	return code == "shared_contribution" || code == "later_change" || code == "intervening_change"
}

type semanticRewindUndo struct {
	epoch    int64
	bytes    []byte
	reverted string
}

type semanticRewindTarget struct{ content, checkpoint []byte }

func (w semanticRewinder) semanticRewindContent(ctx context.Context, d *Document, sessionID string, anchors []string, selected *sourceledger.RewindFile, present sourceledger.RestorableVersion) (*semanticRewindTarget, error) {
	s := w.s
	replicaHead, err := s.store.replicaHead(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	undos, err := s.semanticRewindUndos(ctx, d, sessionID, anchors, replicaHead.Epoch)
	if err != nil {
		return nil, err
	}
	if len(undos) == 0 {
		return nil, nil
	}
	s.replicas.mu.Lock()
	defer s.replicas.mu.Unlock()
	entry, err := s.loadReplica(ctx, d)
	if err != nil {
		return nil, err
	}
	s.replicas.next++
	handle := s.replicas.next
	defer s.replicas.drop(context.WithoutCancel(ctx), handle)
	snapshot, err := s.replicas.engine.Call(ctx, documentcore.Request{Action: "open", Handle: handle, Client: entry.head.HostClient, Update: entry.head.PublishedCheckpoint})
	if err != nil {
		return nil, err
	}
	if snapshot.Text != d.BaseContent {
		return nil, nil
	}
	for _, u := range undos {
		snapshot, err = s.replicas.engine.Call(ctx, documentcore.Request{Action: "undo", Handle: handle, Client: entry.head.HostClient, Undo: u.bytes, Checkpoint: true})
		if err != nil {
			var rejected *documentcore.Rejected
			if errors.As(err, &rejected) {
				return nil, nil
			}
			return nil, err
		}
	}
	file, err := w.undoneFileText(ctx, d, snapshot.Text, selected, present)
	if errors.Is(err, projectsource.ErrSourceWriteConflict) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	content, err := file.bytes()
	if err != nil {
		return nil, err
	}
	return &semanticRewindTarget{content: content, checkpoint: snapshot.Checkpoint}, nil
}

// undoneFileText is text as a file without the selected turns. The encoding and
// line endings they changed go back too, unless a later change chose others.
func (w semanticRewinder) undoneFileText(ctx context.Context, d *Document, text string, selected *sourceledger.RewindFile, present sourceledger.RestorableVersion) (fileText, error) {
	file, err := w.s.documentFileText(ctx, d, text, present.Content)
	if err != nil {
		return fileText{}, err
	}
	before, target, known := versionFormat(selected.Target.Content)
	_, end, endKnown := versionFormat(selected.Expected.Content)
	_, now, nowKnown := versionFormat(present.Content)
	if !known || !endKnown || !nowKnown {
		return file, nil
	}
	if end.encoding == now.encoding {
		file.encoding = target.encoding
	}
	// A single line has no ending to go back to.
	if target.lines != end.lines && end.lines == now.lines && strings.Contains(before, "\n") {
		file.content, file.eol = textfile.WithLineEndingsOf(before, text)
	}
	return file, nil
}

type fileFormat struct {
	encoding string
	lines    lineFormat
}

type lineFormat struct {
	eol   string
	mixed bool
}

// versionFormat reads the text and format of a retained version. UTF-16 without
// a byte order mark does not name itself, so its format is not known.
func versionFormat(raw []byte) (string, fileFormat, bool) {
	text, detection, err := textfile.Decode(raw, textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes))
	if err != nil {
		return "", fileFormat{}, false
	}
	_, eol, mixed := normalizeEOL(text)
	return text, fileFormat{detection.Encoding, lineFormat{eol, mixed}}, true
}

func (w semanticRewinder) semanticRewindUndos(ctx context.Context, d *Document, sessionID string, anchors []string, epoch int64) ([]semanticRewindUndo, error) {
	s := w.s
	encoded, err := json.Marshal(anchors)
	if err != nil {
		return nil, err
	}
	// A missing inverse leaves the selected history incomplete.
	rows, err := s.store.db.QueryContext(ctx, `WITH selected AS (
  SELECT session_id,turn FROM session_source_turns WHERE session_id=? AND opening_message_id IN (SELECT value FROM json_each(?))
 )
 SELECT DISTINCT COALESCE(h.revision,0),COALESCE(h.epoch,0),COALESCE(h.undo_bytes,X''),COALESCE(h.reverted_by,'')
 FROM source_effects e JOIN source_effect_authors a ON a.effect_id=e.id
 JOIN selected t ON t.session_id=a.session_id AND t.turn=a.turn
 LEFT JOIN source_text_contributions c ON c.id=a.contribution_id
 LEFT JOIN editor_document_changes h ON h.document_id=c.document_id AND h.operation_id=c.operation_id AND h.document_id=?
 WHERE e.project_id=? AND e.file_id=? AND a.origin='agent' ORDER BY 1 DESC`, sessionID, string(encoded), d.ID, d.ProjectID, d.FileID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	undos := []semanticRewindUndo{}
	available := true
	for rows.Next() {
		var u semanticRewindUndo
		var revision int64
		if err := rows.Scan(&revision, &u.epoch, s.store.bytes(ctx, &d.ID, &revision, "undo_bytes", &u.bytes), &u.reverted); err != nil {
			return nil, err
		}
		if revision == 0 || u.epoch != epoch || (u.reverted == "" && len(u.bytes) == 0) {
			available = false
		}
		if u.reverted == "" {
			undos = append(undos, u)
		}
	}
	err = rows.Err()
	if err != nil {
		return nil, err
	}
	if !available || len(undos) == 0 {
		return nil, nil
	}
	return undos, nil
}
