package native

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
)

// applyPinned publishes a program's prepared bytes at the destination and
// source revisions it captured. It needs no conversational read and never
// advances one; a moved revision is a conflict and nothing is retried.
func (t *WriteTool) applyPinned(ctx context.Context, input WriteInput, tctx tools.ToolContext, resolved projectpaths.Resolved, review ContentReview) (WriteResult, error) {
	if !capturedPin(input.Destination, toolcontract.DestinationRevision) || !sameLocation(resolved, input.Destination) {
		return WriteResult{}, unsupportedWriteAdmission()
	}
	for _, source := range input.Sources {
		if !capturedPin(source, toolcontract.SourceRevision) {
			return WriteResult{}, unsupportedWriteAdmission()
		}
	}
	revisions := ExecutionRevisions{Boundary: t.Boundary, Memory: input.Memory}
	releaseMetadata, err := revisions.reserveWorking(ctx, 4*readcaps.MaxMutationBytes+(64<<10))
	if err != nil {
		return WriteResult{}, err
	}
	defer releaseMetadata()
	st, current, err := captureDestinationRevision(ctx, tctx, resolved)
	if err != nil {
		return WriteResult{}, err
	}
	if !current.Same(input.Destination) {
		return WriteResult{}, &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: input.Destination, Current: current}
	}
	if err := revisions.Verify(ctx, tctx, input.Sources...); err != nil {
		return WriteResult{}, err
	}
	var before *string
	if current.Mode != toolcontract.AbsentRevision {
		text := st.Content
		before = &text
	}
	checked, err := input.check(ctx, tctx, resolved, st, before != nil)
	if err != nil {
		return WriteResult{}, err
	}
	written, err := t.writeText(ctx, tctx, resolved, st, before, input, review, func(final string) (landing, error) {
		landed, err := landPinnedText(ctx, tctx, checked, resolved, st, input, final, "", func() error { return revisions.Verify(ctx, tctx, input.Sources...) })
		if conflictsWithPin(err) {
			return landing{}, &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: input.Destination, Cause: err}
		}
		return landed, err
	})
	if written.Accepted || written.Saved {
		checked.Report(ctx, tctx)
	}
	return written, err
}

func capturedPin(pin toolcontract.ExecutionRevision, role toolcontract.ExecutionRevisionRole) bool {
	return pin.Validate() == nil && pin.Role == role && pin.Basis == toolcontract.CapturedRevision
}

// conflictsWithPin recognizes the owners' typed refusals of a moved base.
func conflictsWithPin(err error) bool {
	var conflict *ExecutionRevisionConflict
	if err == nil || errors.As(err, &conflict) {
		return false
	}
	// A document moved during review no longer holds the text that was reviewed.
	if errors.Is(err, tools.ErrEditorExecutionConflict) || errors.Is(err, tools.ErrEditorDocumentMoved) || errors.Is(err, errMutationSnapshotMoved) {
		return true
	}
	reject := toolrejection.AsToolReject(err)
	return reject != nil && reject.Code == policycode.TextWriteConflict
}

// landPinnedText lands through the same document owner or write door as a
// conversational write. admitSources runs after review, immediately before
// acceptance, so inputs cannot silently refresh while approval waits. An
// encoding makes newContent the finished file, which an open document takes
// over; empty keeps the representation the destination has.
func landPinnedText(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, resolved projectpaths.Resolved, st sourceview.Text, input WriteInput, newContent, encoding string, admitSources func() error) (landing, error) {
	if err := guardMutationContent("write", resolved.DisplayPath, newContent); err != nil {
		return landing{}, err
	}
	if st.Editor == nil {
		after, err := sourceview.EncodeText("write", resolved.DisplayPath, st.Disk, newContent)
		if err != nil {
			return landing{}, err
		}
		var beforeRaw []byte
		baseSHA := ""
		if st.Disk != nil {
			beforeRaw, baseSHA = st.Disk.RawBytes(), st.Disk.RawSHA256()
		}
		if err := applyAgentFileAdmitted(ctx, tctx, checked, resolvedMutationTarget(resolved), after, beforeRaw, baseSHA, admitSources); err != nil {
			return landing{}, err
		}
		reportLandedEditorConfig(ctx, tctx, resolved, st, newContent)
		return landing{change: mutationContext(st.Content, newContent), publishedSHA256: textfile.SHA256(after)}, nil
	}
	documents, _, ok := sourceview.DocumentsFor(tctx, resolved)
	if !ok {
		return landing{}, &toolrejection.ToolReject{Code: policycode.EditorDocumentChanging, Data: map[string]any{"path": resolved.DisplayPath}}
	}
	pin := input.Destination
	edit := tools.EditorDocumentEdit{DocumentID: st.Editor.ID, ExpectedRevision: pin.DocumentRevision, Content: newContent, Encoding: encoding,
		OperationID: uuid.NewString(), SessionID: tctx.Identity.SessionID, Turn: tctx.Identity.UserTurn, ToolCallID: tctx.Identity.ToolCallID, ToolName: "write",
		Pin: &tools.EditorDocumentPin{Revision: pin.DocumentRevision, BaseSHA256: pin.DiskSHA256, Absent: pin.DiskSHA256 == ""}}
	preview, applied, err := ApplyReviewedDocumentEdit(ctx, tctx, checked, documents, documentEditTarget(resolved), edit, admitSources)
	if err != nil {
		return landing{}, err
	}
	reportLandedEditorConfig(ctx, tctx, resolved, st, newContent)
	landed := landing{change: mutationContext(preview.Before.Text, applied.Document.Text), editor: true, saved: applied.Saved,
		recreated: st.Editor.Absent && applied.Saved, heldVersionID: applied.HeldVersionID, publicationError: applied.PublicationError,
		documentID: applied.Document.ID, acceptedRevision: pin.DocumentRevision + 1}
	if applied.Saved {
		landed.publishedSHA256 = applied.Document.BaseSHA256
	}
	return landed, nil
}

// applyPinnedBytes publishes exact program output at the captured destination.
// An open document still owns its path and takes over the text and encoding of
// the bytes; other destinations receive them through the reviewed, recoverable
// stream door. Either way the file holds the bytes as given. Content review
// shows text as a comparison and asks about other bytes as a whole.
func (t *WriteTool) applyPinnedBytes(ctx context.Context, input WriteInput, tctx tools.ToolContext, resolved projectpaths.Resolved, review ContentReview) (written WriteResult, _ error) {
	if !capturedPin(input.Destination, toolcontract.DestinationRevision) || !sameLocation(resolved, input.Destination) {
		return WriteResult{}, unsupportedWriteAdmission()
	}
	for _, source := range input.Sources {
		if !capturedPin(source, toolcontract.SourceRevision) {
			return WriteResult{}, unsupportedWriteAdmission()
		}
	}
	revisions := ExecutionRevisions{Boundary: t.Boundary, Memory: input.Memory}
	releaseMetadata, err := revisions.reserveWorking(ctx, 4*readcaps.MaxMutationBytes+(64<<10))
	if err != nil {
		return WriteResult{}, err
	}
	defer releaseMetadata()
	if input.Source != nil {
		if input.SourceBytes > readcaps.MaxMutationBytes {
			return t.applyPinnedStream(ctx, input, tctx, resolved, revisions, review)
		}
		releaseBytes, err := revisions.reserveWorking(ctx, 2*input.SourceBytes)
		if err != nil {
			return WriteResult{}, err
		}
		defer releaseBytes()
		input.Bytes = make([]byte, int(input.SourceBytes))
		if _, err := io.ReadFull(input.Source, input.Bytes); err != nil {
			return WriteResult{}, err
		}
		var extra [1]byte
		if n, err := io.ReadFull(input.Source, extra[:]); n != 0 || err != io.EOF {
			return WriteResult{}, errors.New("exact write stream length changed")
		}
	}
	st, current, raw, releaseRaw, err := revisions.captureDestinationBytes(ctx, tctx, resolved, input.Append || !input.Edits)
	defer releaseRaw()
	if err != nil {
		return WriteResult{}, err
	}
	if !current.Same(input.Destination) {
		return WriteResult{}, &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: input.Destination, Current: current}
	}
	if err := revisions.Verify(ctx, tctx, input.Sources...); err != nil {
		return WriteResult{}, err
	}
	checked, err := input.checkPinned(ctx, tctx, resolved, st, current, raw)
	if err != nil {
		return WriteResult{}, err
	}
	defer func() {
		if written.Accepted || written.Saved {
			checked.Report(ctx, tctx)
		}
	}()
	admitSources := func() error { return revisions.Verify(ctx, tctx, input.Sources...) }
	exists := current.Mode != toolcontract.AbsentRevision
	if doc := st.Editor; doc != nil {
		finished := input.Bytes
		if input.Append && exists {
			finished = append(raw, finished...)
		}
		content, encoding, err := DecodeFinishedFile(resolved.DisplayPath, finished)
		if err != nil && doc.IsItsFile {
			// The document has nothing that its file lacks, so bytes that it cannot
			// hold land on the file.
			st.Editor, admitSources = nil, savedTextOnly(ctx, tctx, resolved, input.Destination, admitSources)
			return t.landExactBytes(ctx, tctx, checked, resolved, st, input, raw, exists, review, revisions, admitSources)
		}
		if err != nil {
			return WriteResult{}, err
		}
		// The review compares text with text; the program's line endings return
		// to what it leaves.
		before, text := st.Content, strings.ReplaceAll(content, "\r\n", "\n")
		if before == text && doc.IsItsFile && !doc.Absent {
			if err := reviewSavedBytes(ctx, review, tctx, resolved, input.Destination.DiskSHA256, finished); err != nil {
				return WriteResult{}, err
			}
		}
		return t.writeText(ctx, tctx, resolved, st, &before, WriteInput{Path: input.Path, Content: text, Destination: input.Destination}, review, func(final string) (landing, error) {
			finished, _ := textfile.WithLineEndingsOf(content, final)
			landed, err := landPinnedText(ctx, tctx, checked, resolved, st, input, finished, encoding, admitSources)
			if conflictsWithPin(err) {
				return landing{}, &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: input.Destination, Cause: err}
			}
			return landed, err
		})
	}
	return t.landExactBytes(ctx, tctx, checked, resolved, st, input, raw, exists, review, revisions, admitSources)
}

// landExactBytes lands program output on a file that no document holds text of.
func (t *WriteTool) landExactBytes(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, resolved projectpaths.Resolved, st sourceview.Text, input WriteInput, raw []byte, exists bool, review ContentReview, revisions ExecutionRevisions, admitSources func() error) (WriteResult, error) {
	if input.Append && exists && (st.Disk == nil || int64(len(st.Content))+int64(len(input.Bytes)) > readcaps.MaxMutationBytes) {
		result, err := landPinnedAppend(ctx, tctx, resolved, input.Destination, bytes.NewReader(input.Bytes), int64(len(input.Bytes)), admitSources, reviewBytes(review, tctx))
		if err != nil {
			return WriteResult{}, err
		}
		afterSuccessfulMutationResolved(ctx, tctx, resolved)
		return WriteResult{Path: resolved.DisplayPath, Appended: true, InputBytes: len(input.Bytes), ResultBytes: result.bytes, Accepted: true, Saved: true, PublishedSHA256: result.publishedSHA256}, nil
	}
	proposed := input.Bytes
	if input.Append && exists {
		releaseAppend, err := revisions.reserveWorking(ctx, 2*int64(len(raw))+int64(len(input.Bytes)))
		if err != nil {
			return WriteResult{}, err
		}
		defer releaseAppend()
		proposed = append(append([]byte(nil), raw...), input.Bytes...)
	}
	land := func(final []byte, staged contentReviewer) (landing, error) {
		landed, err := landPinnedBytes(ctx, tctx, checked, resolved, input.Destination, input.Mode, final, admitSources, staged)
		if conflictsWithPin(err) {
			return landing{}, &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: input.Destination, Cause: err}
		}
		return landed, err
	}
	// Bytes the text door accepts keep its gates; everything else is binary.
	if len(proposed) <= readcaps.MaxMutationBytes && utf8.Valid(proposed) && guardMutationContent("write", resolved.DisplayPath, string(proposed)) == nil {
		var before *string
		if exists && st.Disk != nil {
			text := st.Content
			before = &text
		}
		var staged contentReviewer
		if before != nil && *before == string(proposed) {
			staged = reviewSameText(review, tctx)
		}
		return t.writeText(ctx, tctx, resolved, st, before, WriteInput{Path: input.Path, Content: string(proposed), Destination: input.Destination}, review, func(final string) (landing, error) {
			return land([]byte(final), staged)
		})
	}
	landed, err := land(proposed, reviewBytes(review, tctx))
	if err != nil {
		return WriteResult{}, err
	}
	afterSuccessfulMutationResolved(ctx, tctx, resolved)
	return WriteResult{Path: resolved.DisplayPath, Appended: input.Append, InputBytes: len(input.Bytes), ResultBytes: len(proposed),
		Accepted: true, Saved: true, PublishedSHA256: landed.publishedSHA256}, nil
}

// savedTextOnly admits a write over a document's file while nobody has typed into
// the document since it was captured.
func savedTextOnly(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, pin toolcontract.ExecutionRevision, admit func() error) func() error {
	return func() error {
		if err := admit(); err != nil {
			return err
		}
		doc, open, err := sourceview.OpenDocument(ctx, tctx, resolved)
		if err == nil && open && !doc.IsItsFile {
			err = &ExecutionRevisionConflict{Path: resolved.DisplayPath, Pinned: pin}
		}
		return err
	}
}

// checkPinned is check for captured bytes, which need not be text.
func (input WriteInput) checkPinned(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, st sourceview.Text, current toolcontract.ExecutionRevision, raw []byte) (sourceview.Checked, error) {
	if current.Mode == toolcontract.AbsentRevision {
		return sourceview.CheckReplaced(ctx, tctx, resolved.Abs)
	}
	if input.Append || input.Edits {
		return sourceview.Edited(resolved.Abs), nil
	}
	return sourceview.CheckReplaced(ctx, tctx, resolved.Abs, sourceview.Replaced{Abs: resolved.Abs, SHA256: current.DiskSHA256, Content: raw, Document: st.Editor})
}

// DecodeFinishedFile reads the bytes a program leaves in an open document as
// their text, with its own line endings, and their encoding.
func DecodeFinishedFile(path string, finished []byte) (content, encoding string, err error) {
	content, detected, err := textfile.Decode(finished, textfile.LimitsForRaw(readcaps.MaxMutationBytes))
	if errors.Is(err, textfile.ErrRawTooLarge) || errors.Is(err, textfile.ErrTextTooLarge) {
		return "", "", sourceview.MutationSizeReject("write", path, int64(len(finished)))
	}
	if err != nil {
		return "", "", &toolrejection.ToolReject{Code: policycode.WriteBinaryDenied, Data: map[string]any{
			"path": path, "bytes": len(finished), "reason": err.Error() + " in an open text document", "max_file_bytes": readcaps.MaxMutationBytes,
		}}
	}
	return content, detected.Encoding, nil
}

// landPinnedBytes stages final through the agent stream door, which reviews,
// journals and keeps any replaced file recoverable. Immediately before commit
// the destination must still hold the captured bytes (or still be absent),
// and admitSources rechecks the inputs the bytes came from.
func landPinnedBytes(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, resolved projectpaths.Resolved, pin toolcontract.ExecutionRevision, mode os.FileMode, final []byte, admitSources func() error, review contentReviewer) (landing, error) {
	result, err := applyAgentStream(ctx, tctx, checked, agentStreamRequest{ReviewContent: review, Target: resolvedMutationTarget(resolved), Source: bytes.NewReader(final), Mode: newEntryMode(mode),
		BeforeCommit: func(current fseffect.Target, _ fseffect.Result) error {
			if err := verifyRawBase(current, resolved.DisplayPath, pin.DiskSHA256); err != nil {
				return err
			}
			return admitSources()
		}})
	if err != nil {
		return landing{}, err
	}
	return landing{publishedSHA256: result.SHA256}, nil
}

// verifyRawBase compares the held destination with the captured file bytes,
// whatever their size or encoding; an empty base requires absence.
func verifyRawBase(target fseffect.Target, path, baseSHA256 string) error {
	conflict := &toolrejection.ToolReject{Code: policycode.TextWriteConflict, Data: map[string]any{"path": path, "text_base_changed": true}}
	if baseSHA256 == "" {
		if _, err := target.Lstat(); os.IsNotExist(err) {
			return nil
		} else if err != nil {
			return err
		}
		return conflict
	}
	f, err := target.Open()
	if err != nil {
		return conflict
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return conflict
	}
	if hex.EncodeToString(h.Sum(nil)) != baseSHA256 {
		return conflict
	}
	return nil
}
