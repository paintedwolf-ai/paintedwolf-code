package invocation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// ByteRange is a half-open range of an output.
type ByteRange struct{ Start, End int64 }

// OutputScan reports the ranges of an output that hold a known secret, in order.
type OutputScan func(ctx context.Context, output io.Reader) ([]ByteRange, error)

// HasProgramOutputs reports whether a session retains command output.
func (r *SQLRecorder) HasProgramOutputs(ctx context.Context, sessionID string) (bool, error) {
	var present bool
	err := r.database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM invocation_program_outputs o JOIN invocation_programs p ON p.id=o.program_id JOIN invocation_receipts i ON i.id=p.parent_receipt_id WHERE i.session_id=?)`, sessionID).Scan(&present)
	return present, err
}

type retainedOutputRow struct {
	id, program, stream, claim, digest string
	inline                             []byte
	size                               int64
}

// Rescreen masks what scan finds in the session's retained outputs. A mask is as
// long as what it covers, so source mappings and delivered windows stay right.
func (r *ProgramOutputRetention) Rescreen(ctx context.Context, scan OutputScan) (int, error) {
	rows, err := r.retainedOutputs(ctx)
	if err != nil {
		return 0, err
	}
	rewritten := 0
	var failed error
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return rewritten, errors.Join(failed, err)
		}
		changed, err := r.rescreenOutput(ctx, row, scan)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("command output %s: %w", row.id, err))
		}
		if changed {
			rewritten++
		}
	}
	if rewritten > 0 {
		failed = errors.Join(failed, r.Collect(ctx))
	}
	return rewritten, failed
}

func (r *ProgramOutputRetention) retainedOutputs(ctx context.Context) ([]retainedOutputRow, error) {
	rows, err := r.recorder.database.QueryContext(ctx, `SELECT o.id,o.program_id,o.stream,o.retention_claim_id,o.inline_digest,o.inline_body,COALESCE(json_extract(o.blob_json,'$.Size'),0) FROM invocation_program_outputs o JOIN invocation_programs p ON p.id=o.program_id JOIN invocation_receipts i ON i.id=p.parent_receipt_id WHERE i.session_id=? ORDER BY o.id`, r.sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []retainedOutputRow
	for rows.Next() {
		var row retainedOutputRow
		if err := rows.Scan(&row.id, &row.program, &row.stream, &row.claim, &row.digest, &row.inline, &row.size); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (r *ProgramOutputRetention) rescreenOutput(ctx context.Context, row retainedOutputRow, scan OutputScan) (bool, error) {
	if row.digest != "" {
		return r.rescreenInline(ctx, row, scan)
	}
	if row.size == 0 {
		return false, nil
	}
	r.mu.Lock()
	entry := r.entries[row.claim]
	r.mu.Unlock()
	if entry == nil || entry.body == nil {
		return false, fmt.Errorf("retained body has not been reconciled")
	}
	reader, err := entry.body.Open(ctx)
	if err != nil {
		return false, err
	}
	found, err := scan(ctx, reader)
	if err = errors.Join(err, reader.Close()); err != nil || len(found) == 0 {
		return false, err
	}
	err = r.maskBody(ctx, row, entry, found)
	return err == nil, err
}

// maskBody retains a masked copy and moves the output's reference to it. The
// earlier body is released once nothing refers to its claim.
func (r *ProgramOutputRetention) maskBody(ctx context.Context, row retainedOutputRow, entry *programRetainedBody, found []ByteRange) error {
	source, err := entry.body.Open(ctx)
	if err != nil {
		return err
	}
	spill, err := tooloutput.RetainScreenedStream(ctx, tooloutput.ScreenedReader(&maskingReader{ReadCloser: source, ranges: found}), tooloutput.StreamSpillOptions{
		Store: r.store, ClaimID: entry.reference.InitiatingClaimID, MaximumBytes: row.size, PreviewBytes: 4 << 10,
		Admission: r.resources, WorkingMemory: r.resources, RetainedState: r.resources,
	})
	if err != nil {
		return err
	}
	if !spill.Complete {
		return errors.Join(fmt.Errorf("masked output is incomplete"), spill.Failure, spill.Close())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	release, err := r.resources.ReserveProgramState(ctx, 512+int64(len(spill.RetentionClaimID())+len(row.program))*2)
	if err != nil {
		return errors.Join(err, spill.Close())
	}
	masked := r.ownSpill(spill, release)
	body, err := spill.TransferBody(ctx, func(ctx context.Context, reference tooloutput.RetainedStreamReference) error {
		return r.recorder.replaceProgramOutput(ctx, row, reference, spill.Display)
	})
	if err != nil {
		return err
	}
	masked.pending, masked.body = nil, body
	return nil
}

func (r *SQLRecorder) replaceProgramOutput(ctx context.Context, row retainedOutputRow, reference tooloutput.RetainedStreamReference, display tooloutput.StreamDisplay) error {
	blob, err := json.Marshal(reference.Blob)
	if err != nil {
		return err
	}
	preview, _ := outputPreview(display.Preview, reference.Blob.Size)
	return r.replaceOutputRow(ctx, row, `UPDATE invocation_program_outputs SET retention_claim_id=?,blob_id=?,blob_json=?,
		preview=CASE preview WHEN '' THEN '' ELSE ? END,tail_preview=CASE tail_preview WHEN '' THEN '' ELSE ? END,redacted=1
		WHERE id=? AND retention_claim_id=?`,
		reference.RetentionClaimID, reference.Blob.ID, string(blob), preview, outputTail(display.Tail, reference.Blob.Size), row.id, row.claim)
}

func (r *ProgramOutputRetention) rescreenInline(ctx context.Context, row retainedOutputRow, scan OutputScan) (bool, error) {
	found, err := scan(ctx, bytes.NewReader(row.inline))
	if err != nil || len(found) == 0 {
		return false, err
	}
	maskRanges(row.inline, 0, found)
	digest := sha256.Sum256(row.inline)
	err = r.recorder.replaceOutputRow(ctx, row, `UPDATE invocation_program_outputs SET inline_body=?,inline_digest=?,redacted=1 WHERE id=? AND inline_digest=?`,
		row.inline, hex.EncodeToString(digest[:]), row.id, row.digest)
	return err == nil, err
}

// replaceOutputRow runs update and withdraws the claim that a masked source is
// the exact program text.
func (r *SQLRecorder) replaceOutputRow(ctx context.Context, row retainedOutputRow, update string, args ...any) error {
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, update, args...)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, fmt.Errorf("command output changed during screening"))
	}
	if row.stream == "source" {
		if _, err := tx.ExecContext(ctx, `UPDATE invocation_programs SET source_exact=0 WHERE id=?`, row.program); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type maskingReader struct {
	io.ReadCloser
	ranges []ByteRange
	offset int64
}

func (r *maskingReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	maskRanges(p[:n], r.offset, r.ranges)
	r.offset += int64(n)
	return n, err
}

// maskRanges masks the part of each range that falls in a window at offset.
func maskRanges(window []byte, offset int64, ranges []ByteRange) {
	end := offset + int64(len(window))
	for _, found := range ranges {
		from, to := max(found.Start, offset), min(found.End, end)
		if from < to {
			secretmatch.BlankBytes(window[from-offset : to-offset])
		}
	}
}
