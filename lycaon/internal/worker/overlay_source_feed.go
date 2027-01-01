package worker

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/fileedit"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// promoteTarget is one candidate path's project-root state before an overlay lands.
type promoteTarget struct {
	rootID  string
	relPath string
	abs     string
}

// promotionTargets binds baseline spellings to their attached roots before
// reserving open documents. The transaction supplies both file images.
func promotionTargets(
	task *api.WorkerTask,
	roots []projectroot.RootRef,
	paths []string,
) (map[string]promoteTarget, error) {
	if task == nil || strings.TrimSpace(task.ProjectID) == "" || len(paths) == 0 {
		return nil, nil
	}
	out := make(map[string]promoteTarget, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		// Requested paths are baseline spellings; resolve them to their
		// structured identity instead of re-resolving against the active root.
		root, scopeRel, ok := projectroot.ParseBaselinePath(roots, p)
		if !ok || scopeRel == "" || scopeRel == "." {
			return nil, fmt.Errorf("unknown promotion target %q", p)
		}
		abs := filepath.Join(root.Path, filepath.FromSlash(scopeRel))
		t := promoteTarget{rootID: root.ID, relPath: scopeRel, abs: abs}
		out[p] = t
	}
	return out, nil
}

type promotionSourceFacts struct {
	records      []sourceledger.RecordInput
	changes      []sourcefeed.Change
	files        []api.FileEditSnapshot
	filesOmitted int
	omittedFiles fileedit.Omitted
	documents    *promotedDocuments
	// landed names every file and link the promotion changed, also one whose text it does not hold.
	landed []string
}

func (f *promotionSourceFacts) recordFile(edit api.FileEditSnapshot) {
	f.files, f.filesOmitted = f.omittedFiles.Record(f.files, f.filesOmitted, edit)
}

func (f promotionSourceFacts) overlayPromotion() *api.OverlayPromotion {
	if len(f.files) == 0 && f.filesOmitted == 0 {
		return nil
	}
	files := f.files
	if files == nil {
		files = []api.FileEditSnapshot{}
	}
	return &api.OverlayPromotion{Files: files, FilesOmitted: f.filesOmitted}
}

// promotedDocuments carries the editor hold and the imports it stages at commit.
type promotedDocuments struct {
	hold  editordoc.PromotedDocumentHold
	syncs []editordoc.PromotedDocumentSync
}

// holdPromotedDocuments reserves open documents at the landing paths before any bytes land.
func (s *MergeService) holdPromotedDocuments(ctx context.Context, task *api.WorkerTask, targets map[string]promoteTarget, applied []string) (*promotedDocuments, error) {
	if s.Documents == nil || s.Projects == nil || task == nil || strings.TrimSpace(task.ProjectID) == "" {
		return nil, nil
	}
	refs := make([]editordoc.PathRef, 0, len(applied))
	for _, raw := range applied {
		if target, ok := targets[raw]; ok && target.abs != "" {
			refs = append(refs, editordoc.PathRef{RootID: target.rootID, Path: target.relPath})
		}
	}
	if len(refs) == 0 {
		return nil, nil
	}
	p, err := s.Projects.Get(ctx, strings.TrimSpace(task.ProjectID))
	if err != nil || p == nil {
		return nil, err
	}
	hold, err := s.Documents.HoldPromotedDocuments(ctx, p, refs)
	if err != nil {
		return nil, fmt.Errorf("hold promoted editor documents: %w", err)
	}
	return &promotedDocuments{hold: hold}, nil
}

// stageDocuments imports the landed bytes into held documents and attaches their text states to the records.
func (f *promotionSourceFacts) stageDocuments(ctx context.Context) {
	if f.documents == nil || f.documents.hold == nil {
		return
	}
	results := f.documents.hold.Stage(ctx, f.documents.syncs)
	for i := range f.records {
		result, ok := results[editordoc.PathRef{RootID: f.records[i].RootID, Path: f.records[i].Path}]
		if ok {
			f.records[i].TextBefore, f.records[i].TextAfter = result.TextBefore, result.TextAfter
		}
	}
}

func (f *promotionSourceFacts) documentWriter() PromotedDocumentWriter {
	if f.documents == nil || f.documents.hold == nil {
		return nil
	}
	return f.documents.hold
}

// release settles the hold; the first call decides whether staged imports publish.
func (d *promotedDocuments) release(ctx context.Context, committed bool) {
	if d != nil && d.hold != nil {
		d.hold.Release(ctx, committed)
	}
}

// promotedSourceFacts captures the landed bytes before the promotion commit;
// held editor documents are staged only when that commit is imminent.
func promotedSourceFacts(
	ctx context.Context,
	history sourceledger.JobHistory,
	recordSource bool,
	sessionID, toolCallID string,
	workspaceID string,
	userTurn int,
	task *api.WorkerTask,
	targets map[string]promoteTarget,
	applied []string,
	documents *promotedDocuments,
	landed map[string]checkpoint.LandedChange,
) (promotionSourceFacts, error) {
	if task == nil || len(applied) == 0 || len(targets) == 0 {
		return promotionSourceFacts{documents: documents}, nil
	}
	projectID := strings.TrimSpace(task.ProjectID)
	if projectID == "" {
		return promotionSourceFacts{documents: documents}, nil
	}
	ordered, err := orderAppliedByFirstWrite(ctx, history, projectID, task.ID, targets, applied)
	if err != nil {
		return promotionSourceFacts{}, err
	}
	txID := uuid.NewString()
	facts := promotionSourceFacts{
		records:   make([]sourceledger.RecordInput, 0, len(ordered)),
		changes:   make([]sourcefeed.Change, 0, len(ordered)),
		documents: documents,
	}
	identities := make([]string, 0, len(ordered))
	for _, raw := range ordered {
		target, ok := targets[raw]
		if !ok || target.abs == "" {
			continue
		}
		change, written := landed[target.abs]
		if !written {
			continue
		}
		before, after := historyContent(change.Before), historyContent(change.After)
		if before.kind == after.kind && before.sha == after.sha {
			continue
		}
		facts.landed = append(facts.landed, target.abs)
		kind := after.kind
		op := api.SourceChangeOpWrite
		switch {
		case before.kind == "":
			op = api.SourceChangeOpCreate
		case after.kind == "":
			op = api.SourceChangeOpDelete
			kind = before.kind
		}
		link := before.kind == sourceledger.EntryKindLink || after.kind == sourceledger.EntryKindLink
		record := sourceledger.RecordInput{
			RecordLocation: sourceledger.RecordLocation{RootID: target.rootID, Path: target.relPath, EntryKind: kind},
			ProjectID:      projectID,
			Op:             op, Origin: api.SourceChangeOriginAgent,
			SessionID: sessionID, JobID: task.ID, ToolCallID: toolCallID,
			ToolName: toolcontract.ToolCommand,
			Turn:     userTurn, OperationID: txID,
			Cause:        sourceledger.CauseOverlayPromote,
			BeforeSHA256: before.sha, AfterSHA256: after.sha,
			Before: before.body, After: after.body,
			BeforeSize: before.size, AfterSize: after.size}
		if documents != nil && documents.hold != nil && !link {
			if after.kind == sourceledger.EntryKindFile {
				documents.hold.ObserveLanded(ctx, editordoc.PathRef{RootID: target.rootID, Path: target.relPath}, after.sha)
			}
			documents.syncs = append(documents.syncs, editordoc.PromotedDocumentSync{
				RootID: target.rootID, Path: target.relPath,
				SessionID: sessionID, JobID: task.ID, Turn: userTurn,
				ToolCallID: toolCallID, ToolName: toolcontract.ToolCommand,
				Deleted: op == api.SourceChangeOpDelete,
			})
		}
		if recordSource {
			if resolver := history; resolver != nil {
				// The record points at merged bytes while retaining worker attribution.
				version, found, err := resolver.JobVersionForPath(
					ctx, projectID, task.ID, target.rootID, target.relPath,
				)
				if err != nil {
					return promotionSourceFacts{}, fmt.Errorf("read worker version of %s: %w", target.relPath, err)
				}
				if found {
					record.FileID, record.DerivedFromVersionID = version.FileID, version.VersionID
				}
			}
			facts.records = append(facts.records, record)
		}
		if !link {
			if snapshot := promotedFileSnapshot(record); snapshot != nil {
				facts.recordFile(*snapshot)
			}
		}
		facts.changes = append(facts.changes, promotedChange(record, workspaceID, target.abs))
		identities = append(identities, record.FileID)
	}
	facts.changes = joinMovedFiles(facts.changes, identities)
	return facts, nil
}

// promotedChange announces a landing with the attribution its ledger record carries.
func promotedChange(record sourceledger.RecordInput, workspaceID, abs string) sourcefeed.Change {
	return sourcefeed.Change{
		ProjectID: record.ProjectID, WorkspaceID: workspaceID, RootID: record.RootID, Path: record.Path,
		WorkspaceKind: api.SourceWorkspaceKindProject, BranchID: record.BranchID,
		Op: record.Op, Origin: record.Origin,
		SessionID: record.SessionID, JobID: record.JobID, Turn: record.Turn, ToolCallID: record.ToolCallID,
		AfterSHA256: record.AfterSHA256, AbsPath: abs,
	}
}

// joinMovedFiles announces the deletion and the creation of one file as its
// move. fileIDs names the file of each change.
func joinMovedFiles(changes []sourcefeed.Change, fileIDs []string) []sourcefeed.Change {
	left := map[string]int{}
	for i, change := range changes {
		if change.Op == api.SourceChangeOpDelete && fileIDs[i] != "" {
			left[fileIDs[i]] = i
		}
	}
	joined := map[int]bool{}
	for i := range changes {
		from, moved := left[fileIDs[i]]
		if !moved || changes[i].Op != api.SourceChangeOpCreate {
			continue
		}
		changes[i].Op = api.SourceChangeOpRename
		changes[i].FromRootID, changes[i].FromPath, changes[i].FromAbsPath = changes[from].RootID, changes[from].Path, changes[from].AbsPath
		joined[from] = true
	}
	out := changes[:0]
	for i, change := range changes {
		if !joined[i] {
			out = append(out, change)
		}
	}
	return out
}

// Text snapshots require retained, decodable bytes.
func promotedFileSnapshot(record sourceledger.RecordInput) *api.FileEditSnapshot {
	if record.BeforeSHA256 != "" && record.Before == nil || record.AfterSHA256 != "" && record.After == nil {
		return nil
	}
	limits := textfile.LimitsForRaw(sourceblob.MaxRevisionContentBytes)
	beforeDoc, _, beforeErr := textfile.Open(record.Before, limits)
	afterDoc, _, afterErr := textfile.Open(record.After, limits)
	if beforeErr != nil || afterErr != nil {
		return nil
	}
	snapshot := &api.FileEditSnapshot{RootID: record.RootID, Path: record.Path, After: afterDoc.Text(), Deleted: record.Op == api.SourceChangeOpDelete}
	if record.BeforeSHA256 != "" {
		before := beforeDoc.Text()
		snapshot.Before = &before
	}
	return snapshot
}

type promotionContent struct {
	kind, sha string
	body      []byte
	size      int64
}

func historyContent(entry checkpoint.LandedEntry) promotionContent {
	switch entry.Kind {
	case layeredfs.EntrySymlink:
		body, sha, size := sourceledger.LinkContent(entry.LinkTarget)
		return promotionContent{kind: sourceledger.EntryKindLink, body: body, sha: sha, size: size}
	case layeredfs.EntryRegular:
		body := entry.Body
		if entry.Size > sourceblob.MaxRevisionContentBytes {
			body = nil
		}
		return promotionContent{kind: sourceledger.EntryKindFile, body: body, sha: entry.SHA256, size: entry.Size}
	default:
		return promotionContent{}
	}
}

// orderAppliedByFirstWrite preserves worker write order.
func orderAppliedByFirstWrite(
	ctx context.Context,
	ledger sourceledger.JobHistory,
	projectID, jobID string,
	targets map[string]promoteTarget,
	applied []string,
) ([]string, error) {
	if len(applied) == 0 {
		return nil, nil
	}
	pending := make([]string, 0, len(applied))
	seen := make(map[string]struct{}, len(applied))
	byKey := make(map[sourceledger.JobPath]string, len(applied))
	for _, p := range applied {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		pending = append(pending, p)
		if target, ok := targets[p]; ok {
			byKey[sourceledger.JobPath{RootID: target.rootID, Path: target.relPath}] = p
		}
	}
	if ledger == nil || strings.TrimSpace(projectID) == "" || strings.TrimSpace(jobID) == "" {
		return pending, nil
	}
	firstWrite, err := ledger.JobPathFirstWriteOrder(ctx, projectID, jobID)
	if err != nil {
		return nil, fmt.Errorf("read worker write order: %w", err)
	}
	if len(firstWrite) == 0 {
		return pending, nil
	}
	out := make([]string, 0, len(pending))
	claimed := make(map[string]struct{}, len(pending))
	for _, written := range firstWrite {
		raw, ok := byKey[written]
		if !ok {
			continue
		}
		if _, ok := claimed[raw]; ok {
			continue
		}
		claimed[raw] = struct{}{}
		out = append(out, raw)
	}
	for _, p := range pending {
		if _, ok := claimed[p]; ok {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}
