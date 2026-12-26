package invocation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/outputspace"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// ProgramOutputResources admits what the outputs of a chat hold on disk and in
// memory. It is not a command's per-program budget.
type ProgramOutputResources interface {
	tooloutput.KeptAdmission
	tooloutput.StreamStateAdmission
	tooloutput.StreamMemoryAdmission
}

// ProgramOutputRetention stores the outputs of one chat. A text belongs to its
// row from the moment the row is written; nothing of it stays in memory, so a
// restart has nothing to rebuild.
type ProgramOutputRetention struct {
	recorder  *SQLRecorder
	store     blobstore.Store
	resources ProgramOutputResources
	sessionID string
	outputDir string
	// inputs admits one codec at a time for reviewed inputs, which arrive in parallel.
	inputs sync.Mutex
}

// NewProgramOutputRetention keeps a chat's outputs in store and names outputDir
// as the folder of their published copies.
func NewProgramOutputRetention(ctx context.Context, recorder *SQLRecorder, store blobstore.Store, sessionID, outputDir string, resources ProgramOutputResources) (*ProgramOutputRetention, error) {
	if ctx == nil || sessionID == "" || recorder == nil || recorder.database == nil || resources == nil {
		return nil, fmt.Errorf("program output retention requires recorder and resource admission")
	}
	store = recorder.ProgramBlobStore(ctx, store)
	store.Dir = tooloutput.ToolOutputSpillDir
	return &ProgramOutputRetention{recorder: recorder, store: store, resources: resources, sessionID: strings.Clone(sessionID), outputDir: outputDir}, nil
}

// Attach records a stored text with its program. The caller closes spill
// whatever the outcome: that discards only a text no row names.
func (r *ProgramOutputRetention) Attach(ctx context.Context, program string, output RetainedOutput, spill *tooloutput.StreamSpill) ([]toolcontract.StreamSourceMapping, error) {
	if r == nil || ctx == nil || spill == nil {
		return nil, fmt.Errorf("output attachment requires retained stream")
	}
	var scoped bool
	if err := r.recorder.database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM invocation_programs p JOIN invocation_receipts i ON i.id=p.parent_receipt_id WHERE p.id=? AND i.session_id=?)`, program, r.sessionID).Scan(&scoped); err != nil {
		return nil, err
	}
	if !scoped {
		return nil, fmt.Errorf("output attachment belongs to another session")
	}
	return r.recorder.AttachProgramOutput(ctx, program, output, spill, r.resources)
}

// ProgramOutputRead holds the actual scoped reader and its retained byte identity.
type ProgramOutputRead struct {
	Reader io.ReadCloser
	Blob   blobstore.Blob
}

// Open names an actual durable reference in this session/program. It neither
// establishes delivered-source evidence nor treats readable bytes as completion.
func (r *ProgramOutputRetention) Open(ctx context.Context, session, program, reference string) (*ProgramOutputRead, error) {
	if r == nil || ctx == nil || session != r.sessionID {
		return nil, fmt.Errorf("output read requires actual session scope")
	}
	release, err := r.resources.Reserve(ctx, 64<<10)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("output query admission returned no lease")
	}
	defer release()
	tx, err := beginOutputRead(ctx, r.recorder.database)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	selection := ` FROM invocation_program_outputs o JOIN invocation_programs p ON p.id=o.program_id JOIN invocation_receipts r ON r.id=p.parent_receipt_id WHERE o.program_id=? AND o.reference=? AND r.session_id=?` + publishedProgramOutput
	var size, inlineSize int64
	if err := tx.QueryRowContext(ctx, `SELECT length(CAST(o.retention_claim_id AS BLOB)),COALESCE(length(o.inline_body),-1)`+selection, program, reference, session).Scan(&size, &inlineSize); err != nil {
		return nil, err
	}
	if size < 0 || size > 1<<30 {
		return nil, fmt.Errorf("output claim exceeds supported read bound")
	}
	if inlineSize >= 0 {
		if inlineSize > maxInlineProgramInput {
			return nil, fmt.Errorf("inline input exceeds supported read bound")
		}
		releaseBody, reserveErr := r.resources.Reserve(ctx, inlineSize+4096)
		if reserveErr != nil {
			return nil, reserveErr
		}
		if releaseBody == nil {
			return nil, fmt.Errorf("inline input read admission returned no lease")
		}
		var body []byte
		var digest string
		if err = tx.QueryRowContext(ctx, `SELECT o.inline_body,o.inline_digest`+selection, program, reference, session).Scan(&body, &digest); err != nil {
			releaseBody()
			return nil, err
		}
		sum := sha256.Sum256(body)
		if int64(len(body)) != inlineSize || hex.EncodeToString(sum[:]) != digest {
			releaseBody()
			return nil, fmt.Errorf("%w: inline input body differs from its durable digest", blobstore.ErrCorruptStream)
		}
		if err = tx.Commit(); err != nil {
			releaseBody()
			return nil, err
		}
		return &ProgramOutputRead{Reader: &inlineInputReader{Reader: bytes.NewReader(body), release: releaseBody}}, nil
	}
	var state outputspace.State
	var encoded string
	reading := tooloutput.RetainedStreamReference{}
	if err := tx.QueryRowContext(ctx, `SELECT o.state,o.retention_claim_id,o.initiating_claim_id,o.blob_json`+selection, program, reference, session).Scan(&state, &reading.RetentionClaimID, &reading.InitiatingClaimID, &encoded); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if state != outputspace.StatePresent {
		return nil, ErrOutputReleased
	}
	if err := json.Unmarshal([]byte(encoded), &reading.Blob); err != nil {
		return nil, fmt.Errorf("%w: %w", blobstore.ErrCorruptStream, err)
	}
	reader, err := tooloutput.OpenRetainedStream(ctx, r.store, reading, r.resources)
	if err != nil {
		return nil, err
	}
	return &ProgramOutputRead{Reader: reader, Blob: reading.Blob}, nil
}

// ErrOutputReleased reports a text that made room for newer output.
var ErrOutputReleased = errors.New("stored output made room for newer output")

// Remove deletes a text that made room, with its published copy.
func (r *ProgramOutputRetention) Remove(ctx context.Context, id string) error {
	output := scratch.CommandOutput{}
	var claim, blobID string
	if err := r.recorder.database.QueryRowContext(ctx, `SELECT program_id,COALESCE(execution_id,''),stream,retention_claim_id,COALESCE(blob_id,'') FROM invocation_program_outputs WHERE id=?`, id).
		Scan(&output.ProgramID, &output.ExecutionID, &output.Stream, &claim, &blobID); err != nil {
		return err
	}
	if err := scratch.RemoveCommandOutput(r.outputDir, output); err != nil {
		return err
	}
	return tooloutput.RemoveRetainedStream(r.store, claim, blobID)
}

// BeginProgram records a program together with its source. The caller closes
// spill whatever the outcome.
func (r *ProgramOutputRetention) BeginProgram(ctx context.Context, in toolcontract.ProgramStart, spill *tooloutput.StreamSpill, redacted bool) error {
	if r == nil || ctx == nil || spill == nil {
		return fmt.Errorf("program source retention requires actual stream")
	}
	var scoped bool
	if err := r.recorder.database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM invocation_receipts WHERE id=? AND session_id=? AND status='running')`, in.Version.ParentReceiptID, r.sessionID).Scan(&scoped); err != nil {
		return err
	}
	if !scoped {
		return fmt.Errorf("program source parent belongs to another session")
	}
	return r.recorder.BeginProgramWithSource(ctx, in, spill, redacted)
}

func beginOutputRead(ctx context.Context, database db.Handle) (*sql.Tx, error) {
	if reader, ok := database.(db.ReadHandle); ok {
		return reader.BeginReadTx(ctx)
	}
	return database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}
