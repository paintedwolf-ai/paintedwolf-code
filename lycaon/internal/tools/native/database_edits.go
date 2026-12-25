package native

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type databaseEdit struct {
	path     projectpaths.Resolved
	pin      toolcontract.ExecutionRevision
	original sourceview.Text
	proposed string
	disk     []byte
	editor   tools.EditorDocuments
	edit     tools.EditorDocumentEdit
	change   tools.FileChange
	stream   *agentStreamStage
	release  func()
}

func (d *databaseEdit) close() {
	if d.stream != nil {
		d.stream.Close()
	}
	if d.release != nil {
		d.release()
	}
}

func applyDatabaseHunks(text string, hunks []relation.Hunk) (string, error) {
	var out strings.Builder
	last := 0
	for _, h := range hunks {
		if h.Start < last || h.End <= h.Start || h.End > len(text) || text[h.Start:h.End] != h.Original || !utf8.ValidString(h.Original) || !utf8.ValidString(h.Replacement) || h.Digest != hunks[0].Digest || h.Path != hunks[0].Path {
			return "", workspace.ErrSourceChanged
		}
		out.WriteString(text[last:h.Start])
		out.WriteString(h.Replacement)
		last = h.End
	}
	out.WriteString(text[last:])
	return out.String(), nil
}

// DatabaseChanges obtains the actual document/file bases for the person
// reviewing a proposal. A catalog row or a graph hash cannot be used as one.
func (e ExecutionRevisions) DatabaseChanges(ctx context.Context, tc tools.ToolContext, entry workspace.Entry, preview relation.Preview, bases []string) ([]tools.FileChange, func(), error) {
	items, err := e.databaseEdits(ctx, tc, entry, preview, bases)
	if err != nil {
		return nil, nil, err
	}
	changes := make([]tools.FileChange, len(items))
	for i, item := range items {
		changes[i] = item.change
	}
	return changes, func() {
		for _, item := range items {
			item.close()
		}
	}, nil
}
func (e ExecutionRevisions) databaseEdits(ctx context.Context, tc tools.ToolContext, entry workspace.Entry, preview relation.Preview, bases []string) ([]*databaseEdit, error) {
	if e.Memory == nil || tc.Host.Databases == nil || tc.Source.ReadOnly || tc.Source.AskMode || len(bases) == 0 {
		return nil, workspace.ErrUnavailable
	}
	var items []*databaseEdit
	ready := false
	defer func() {
		if !ready {
			for _, item := range items {
				item.close()
			}
		}
	}()
	for h := preview.Hunks; len(h) > 0; {
		n := 1
		for n < len(h) && h[n].Path == h[0].Path {
			n++
		}
		if len(items) >= len(bases) {
			return nil, workspace.ErrUnavailable
		}
		d := new(databaseEdit)
		base := bases[len(items)]
		items = append(items, d)
		var err error
		d.path, d.original, d.pin, err = e.databaseBase(ctx, tc, entry, h[0])
		if err != nil {
			return nil, err
		}
		if databaseRevision(d.pin) != base {
			return nil, workspace.ErrSourceChanged
		}
		size := int64(len(d.original.Content))
		for _, change := range h[:n] {
			size += int64(len(change.Replacement))
		}
		if size > sourceblob.MaxRevisionContentBytes {
			return nil, shell.ErrQuota
		}
		d.release, err = e.Memory.ReserveProgramState(ctx, 12*size+16384)
		if err != nil {
			return nil, err
		}
		d.proposed, err = applyDatabaseHunks(d.original.Content, h[:n])
		if err != nil {
			return nil, err
		}
		if err := guardMutationContent("write", d.path.DisplayPath, d.proposed); err != nil {
			return nil, publicationFailure(err)
		}
		if err := d.preview(ctx, tc); err != nil {
			return nil, err
		}
		if d.change.Preview.PreviewNote != "" || d.change.Preview.Before != d.original.Content || d.change.Preview.After != d.proposed {
			return nil, workspace.ErrUnavailable
		}
		h = h[n:]
	}
	if len(items) != len(bases) {
		return nil, workspace.ErrUnavailable
	}
	ready = true
	return items, nil
}

func (d *databaseEdit) preview(ctx context.Context, tc tools.ToolContext) error {
	if doc := d.original.Editor; doc != nil {
		owner, _, ok := sourceview.DocumentsFor(tc, d.path)
		if !ok {
			return workspace.ErrUnavailable
		}
		d.editor = owner
		d.edit = tools.EditorDocumentEdit{RetainDraft: doc.Dirty, DocumentID: doc.ID, ExpectedRevision: d.pin.DocumentRevision, ReviewedRevision: d.pin.DocumentRevision, Content: d.proposed, OperationID: uuid.NewString(), SessionID: tc.Identity.SessionID, Turn: tc.Identity.UserTurn, ToolCallID: tc.Identity.ToolCallID, ToolName: "command", Pin: &tools.EditorDocumentPin{Revision: d.pin.DocumentRevision, BaseSHA256: d.pin.DiskSHA256, Absent: doc.Absent}}
		previews, err := owner.PreviewAgentEdits(ctx, tc.Identity.ProjectID, []tools.EditorDocumentEdit{d.edit})
		if err != nil && !conflictsWithPin(err) {
			return workspace.Unreadable(err)
		}
		if err != nil || len(previews) != 1 || previews[0].Before.ID != doc.ID || previews[0].Before.Revision != d.pin.DocumentRevision {
			return workspace.ErrSourceChanged
		}
		d.change = editorFileChange(tc, d.path, previews[0])
		return nil
	}
	if d.original.Disk == nil {
		return workspace.ErrUnavailable
	}
	raw, err := sourceview.EncodeText("write", d.path.DisplayPath, d.original.Disk, d.proposed)
	if err != nil {
		return publicationFailure(err)
	}
	d.disk = raw
	mutation := agentMutation{AbsPath: d.path.Abs, Op: api.SourceChangeOpWrite, Before: d.original.Disk.RawBytes(), After: raw, BeforeSHA256: d.pin.DiskSHA256}
	mutation.AfterSHA256 = hashExistingBytes(raw)
	d.change = tools.FileChange{Preview: agentMutationPreview(tc, mutation, d.path.EffectLocation(), fseffect.Location{}), Path: d.path.Abs}
	return nil
}

// PublishDatabaseChanges is the person-only publication callback. Each owner
// receives its own durable operation identity. Applying an editor edit through
// a second filesystem journal would bypass the document's accepted version.
func (e ExecutionRevisions) PublishDatabaseChanges(tc tools.ToolContext, entry workspace.Entry, enter func(string, []string) (func(), error)) workspace.Publish {
	return func(ctx context.Context, in relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) (_ []workspace.FileResult, err error) {
		defer func() { err = publicationFailure(err) }()
		if tc.Source.SourceMutations == nil || in.RootID != entry.Key || prepared == nil || enter == nil {
			return nil, workspace.ErrUnavailable
		}
		// Verify resolves writes. Its default recorder targets the currently open
		// prompt, so capture the exact reviewed destinations in enter instead.
		tc.Source.MutationRecorder = nil
		edits, err := e.databaseEdits(ctx, tc, entry, p, bases)
		if err != nil {
			return nil, err
		}
		defer func() {
			for _, d := range edits {
				d.close()
			}
		}()
		validate := func() error { return tc.Host.Databases.Guard(ctx, []string{entry.Key}, func() error { return nil }) }
		var plans []sourceeffect.Plan
		var pins []toolcontract.ExecutionRevision
		for _, d := range edits {
			pins = append(pins, d.pin)
			if d.editor != nil {
				if err := tc.ReviewFileChanges(ctx, d.change); err != nil {
					return nil, err
				}
				continue
			}
			target := resolvedMutationTarget(d.path)
			stream, _, err := stageAgentStream(ctx, tc, agentStreamRequest{Memory: e.Memory, Target: target, Source: bytes.NewReader(d.disk), BeforeCommit: func(current fseffect.Target, _ fseffect.Result) error {
				return verifyTextWriteBase(current, d.path.Abs, d.pin.DiskSHA256)
			}})
			if err != nil {
				return nil, err
			}
			d.stream = stream
			record, change, ok := agentCommitInputs(tc, stream.mutation)
			if !ok || record.RootID != entry.RootID() || stream.mutation.AfterSHA256 != d.change.Preview.AfterSHA256 {
				return nil, workspace.ErrUnavailable
			}
			plans = append(plans, sourceeffect.Plan{Record: record, Change: change, Target: target.Location})
		}
		if err := e.Verify(ctx, tc, pins...); err != nil {
			return nil, err
		}
		if err := validate(); err != nil {
			return nil, err
		}
		// Acquire the same session gate as Undo only after every review.
		if len(edits) == 0 {
			return nil, workspace.ErrStale
		}
		dir := edits[0].path.Root.Path
		paths := make([]string, len(edits))
		for j, d := range edits {
			if d.path.Root.Path != dir {
				return nil, workspace.ErrStale
			}
			paths[j] = d.pin.Path
		}
		unlock, err := enter(dir, paths)
		if err != nil {
			return nil, err
		}
		defer unlock()
		journal := tc.Source.SourceMutations
		var pending sourceeffect.PendingEffects
		var diskIDs []string
		if len(plans) > 0 {
			pending, err = journal.PrepareEffects(ctx, e.Memory, plans)
			if err != nil {
				return nil, err
			}
			defer pending.Close()
			diskIDs = pending.IDs()
		}
		return e.publishDatabaseEdits(ctx, tc, edits, pending, diskIDs, entry.Key, prepared)
	}
}

func (e ExecutionRevisions) publishDatabaseEdits(ctx context.Context, tc tools.ToolContext, edits []*databaseEdit, pending sourceeffect.PendingEffects, diskIDs []string, key string, prepared func([]string) error) ([]workspace.FileResult, error) {
	ids := make([]string, len(edits))
	index := 0
	for i, d := range edits {
		if d.editor != nil {
			ids[i] = EditorReviewRef{DocumentID: d.edit.DocumentID, OperationID: d.edit.OperationID}.String()
			continue
		}
		if index < len(diskIDs) {
			ids[i] = diskIDs[index]
		}
		index++
	}
	completions := make([]sourceeffect.Completion, index)
	err := prepared(ids)
	results := slices.Repeat([]workspace.FileResult{workspace.FileNotSaved}, len(edits))
	index = 0
	for i, d := range edits {
		if err != nil {
			break
		}
		if err = e.Verify(ctx, tc, d.pin); err != nil {
			break
		}
		if d.editor != nil {
			var applied tools.EditorDocumentApplied
			entered := false
			applyErr := tc.Host.Databases.Guard(ctx, []string{key}, func() error {
				entered = true
				var err error
				applied, err = d.editor.ApplyAgentEdit(ctx, tc.Identity.ProjectID, d.edit)
				return err
			})
			if applyErr != nil {
				err = applyErr
				if entered && !conflictsWithPin(err) {
					results[i] = workspace.FileUnknown
				}
				break
			}
			recordLandedDocument(tc, applied.Document)
			observed := applied.Saved && applied.Document.BaseSHA256 == d.change.Preview.AfterSHA256
			if d.edit.RetainDraft && !applied.Saved {
				observed = applied.HeldVersionID != "" && applied.Document.Text == d.proposed && applied.Document.BaseSHA256 == d.pin.DiskSHA256
			}
			if !observed || applied.PublicationError != nil {
				err, results[i] = workspace.ErrStale, workspace.FileUnknown
				break
			}
		} else {
			d.stream.batchPrepared = true
			c := &completions[index]
			index++
			err = tc.Host.Databases.Guard(ctx, []string{key}, func() error {
				c.Attempted = true
				c.Result, c.Err = d.stream.publish(ctx, tc)
				return c.Err
			})
			if !c.Result.Publication.Committed() {
				if err == nil {
					err = workspace.ErrStale
				}
				break
			}
			recordAgentMutationPaths(context.WithoutCancel(ctx), tc, d.stream.mutation)
		}
		results[i] = workspace.FileSaved
		tc.RecordModelAuthoredCredentials(ctx, d.path.Abs, []byte(d.proposed))
		reportLandedEditorConfig(ctx, tc, d.path, d.original, d.proposed)
	}
	if pending != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		settlement := pending.Record(cleanup, completions)
		if settlement == nil {
			settlement = tc.Source.SourceMutations.SettleEffects(cleanup, []sourceeffect.PendingEffects{pending})
		}
		if settlement != nil {
			err = errors.Join(err, settlement)
			// The record of these files is what a later check reads.
			index = 0
			for i, d := range edits {
				if d.editor == nil {
					if completions[index].Attempted {
						results[i] = workspace.FileUnknown
					}
					index++
				}
			}
		}
	}
	return results, err
}

const editorReviewRefPrefix = "editor/"

// EditorReviewRef names a reviewed editor operation by both document and
// operation ID so reconciliation can tell a missing receipt on a live document
// apart from a receipt cascade-deleted when the document was superseded.
type EditorReviewRef struct {
	DocumentID  string
	OperationID string
}

// Valid reports whether both IDs are present and contain no separator.
func (r EditorReviewRef) Valid() bool {
	return r.DocumentID != "" && r.OperationID != "" &&
		!strings.Contains(r.DocumentID, "/") && !strings.Contains(r.OperationID, "/")
}

// String encodes a valid reference as "editor/<documentID>/<operationID>".
func (r EditorReviewRef) String() string {
	if !r.Valid() {
		return ""
	}
	return editorReviewRefPrefix + r.DocumentID + "/" + r.OperationID
}

// ParseEditorReviewRef reports whether raw is an editor review reference.
// Malformed editor references return (zero, true) so callers treat them as
// unsettled instead of querying the disk journal.
func ParseEditorReviewRef(raw string) (EditorReviewRef, bool) {
	rest, ok := strings.CutPrefix(raw, editorReviewRefPrefix)
	if !ok {
		return EditorReviewRef{}, false
	}
	docID, opID, ok := strings.Cut(rest, "/")
	if !ok {
		return EditorReviewRef{}, true
	}
	ref := EditorReviewRef{DocumentID: docID, OperationID: opID}
	if !ref.Valid() {
		return EditorReviewRef{}, true
	}
	return ref, true
}

func ObserveReviewedPublication(tc tools.ToolContext, entry workspace.Entry) workspace.ObservePublication {
	return func(ctx context.Context, raw string) (bool, bool) {
		if ref, isEditor := ParseEditorReviewRef(raw); isEditor {
			if !ref.Valid() {
				return false, false
			}
			owner, ok := tc.Source.EditorDocuments.(interface {
				ReviewedEditStatus(context.Context, string, string, string, string) (bool, bool)
			})
			if !ok {
				return false, false
			}
			return owner.ReviewedEditStatus(ctx, tc.Identity.ProjectID, entry.RootID(), ref.DocumentID, ref.OperationID)
		}
		owner, ok := tc.Source.SourceMutations.(interface {
			ReviewedSourceStatus(context.Context, string, string, string, string) (bool, bool)
		})
		if !ok {
			return false, false
		}
		return owner.ReviewedSourceStatus(ctx, tc.Identity.ProjectID, entry.RootID(), tc.Identity.SessionID, raw)
	}
}
