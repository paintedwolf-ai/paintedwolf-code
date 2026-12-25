package invocation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// ProgramOutputResources is session output-lifetime accounting. It is not a new
// command's per-program state budget. The existing session output lifecycle owns
// one retention instance and reconstructs its session before admitting streams.
type ProgramOutputResources interface {
	tooloutput.SpillAdmission
	tooloutput.StreamStateAdmission
	tooloutput.StreamMemoryAdmission
}

// ProgramOutputRetention keeps actual body tokens in the invocation/output
// lifecycle. It stores no interpreter continuation and supplies no authority.
// Failed/ambiguous attachments keep their original wrapper and leases until an
// authoritative database read establishes attachment or safe collection.
type ProgramOutputRetention struct {
	recorder  *SQLRecorder
	store     blobstore.Store
	resources ProgramOutputResources
	sessionID string
	mu        sync.Mutex
	entries   map[string]*programRetainedBody
	ready     bool
	release   func()
}

type programRetainedBody struct {
	reference tooloutput.RetainedStreamReference
	body      *tooloutput.RetainedStreamBody
	pending   *tooloutput.StreamSpill
	release   func()
}

func NewProgramOutputRetention(ctx context.Context, recorder *SQLRecorder, store blobstore.Store, sessionID string, resources ProgramOutputResources) (*ProgramOutputRetention, error) {
	if ctx == nil || sessionID == "" || recorder == nil || recorder.database == nil || resources == nil {
		return nil, fmt.Errorf("program output retention requires recorder and resource admission")
	}
	release, err := resources.ReserveProgramState(ctx, 4096+int64(len(sessionID))*2)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("output lifetime admission returned no lease")
	}
	store = recorder.ProgramBlobStore(ctx, store)
	store.Dir = tooloutput.ToolOutputSpillDir
	return &ProgramOutputRetention{recorder: recorder, store: store, resources: resources, sessionID: strings.Clone(sessionID), entries: make(map[string]*programRetainedBody), release: release}, nil
}

// Attach retains the actual body after the existing receipt operation commits.
// A caller owns spill until this method reserves its lifetime entry. Afterwards
// every outcome remains owned here, including an ambiguous commit failure.
func (r *ProgramOutputRetention) Attach(ctx context.Context, program string, output RetainedOutput, spill *tooloutput.StreamSpill) ([]toolcontract.StreamSourceMapping, error) {
	if r == nil || ctx == nil || spill == nil {
		return nil, fmt.Errorf("output attachment requires retained stream")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ready || r.release == nil {
		return nil, fmt.Errorf("program output recovery is incomplete")
	}
	var scoped bool
	if err := r.recorder.database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM invocation_programs p JOIN invocation_receipts i ON i.id=p.parent_receipt_id WHERE p.id=? AND i.session_id=?)`, program, r.sessionID).Scan(&scoped); err != nil {
		return nil, err
	}
	if !scoped {
		return nil, fmt.Errorf("output attachment belongs to another session")
	}
	claim := spill.RetentionClaimID()
	if r.entries[claim] != nil {
		return nil, fmt.Errorf("output retention claim is already owned")
	}
	release, err := r.resources.ReserveProgramState(ctx, 512+int64(len(claim)+len(program)+len(output.Reference))*2)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("output lifetime entry returned no lease")
	}
	entry := r.ownSpill(spill, release)
	body, mappings, err := r.recorder.AttachProgramOutput(ctx, program, output, spill, r.resources)
	if err != nil {
		return nil, err
	}
	entry.pending = nil
	entry.body = body
	return mappings, nil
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
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ready || r.release == nil {
		return nil, fmt.Errorf("program output recovery is incomplete")
	}
	scratch, err := r.resources.Reserve(ctx, 64<<10)
	if err != nil {
		return nil, err
	}
	if scratch == nil {
		return nil, fmt.Errorf("output query admission returned no lease")
	}
	defer scratch()
	tx, err := db.BeginReadSnapshot(ctx, r.recorder.database)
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
			return nil, fmt.Errorf("inline input body differs from its durable digest")
		}
		if err = tx.Commit(); err != nil {
			releaseBody()
			return nil, err
		}
		return &ProgramOutputRead{Reader: &inlineInputReader{Reader: bytes.NewReader(body), release: releaseBody}}, nil
	}
	release, err := r.resources.ReserveProgramState(ctx, 4096+size*4)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("output read admission returned no lease")
	}
	defer release()
	var claim string
	if err := tx.QueryRowContext(ctx, `SELECT o.retention_claim_id`+selection, program, reference, session).Scan(&claim); err != nil {
		return nil, err
	}
	entry := r.entries[claim]
	if entry == nil || entry.body == nil {
		return nil, fmt.Errorf("durable output body has not been reconciled")
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	reader, err := entry.body.Open(ctx)
	if err != nil {
		return nil, err
	}
	return &ProgramOutputRead{Reader: reader, Blob: entry.reference.Blob}, nil
}

// Collect rechecks durable references before touching claims. It never closes a
// still-attached token: even a failed Close would gate that token's future reads.
// Active readers and other blob references keep the original leases for retry.
func (r *ProgramOutputRetention) Collect(ctx context.Context) error {
	if r == nil || ctx == nil || r.recorder == nil || r.resources == nil {
		return fmt.Errorf("output collection requires context and initialized lifetime")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.release == nil {
		return nil
	}
	// Multiple references can share one physical blob. Earlier Close attempts
	// retain quota until the last actual claim permits collection. Retry those
	// known local failures once after collection progress, rather than exposing a
	// transient ordering failure or spinning on foreign/active references.
	for pass := 0; pass < 2; pass++ {
		var failures error
		collected := false
		for claim, entry := range r.entries {
			var retained bool
			err := r.recorder.database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM invocation_program_outputs WHERE retention_claim_id=?)`, claim).Scan(&retained)
			if err != nil {
				return err
			}
			if retained {
				continue
			}
			if entry.pending != nil {
				err = entry.pending.Close()
			} else {
				err = entry.body.Close()
			}
			if err != nil {
				failures = errors.Join(failures, err)
				continue
			}
			collected = true
			entry.release()
			delete(r.entries, claim)
		}
		if failures == nil || !collected || pass == 1 {
			return failures
		}
	}
	return nil
}

// Close succeeds only after callers release durable references and active reads.
// Shutdown does not erase database refs or convert failed collection into free
// quota. A blocked Close keeps this lifetime available for reconciliation.
func (r *ProgramOutputRetention) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	closed := r.release == nil
	r.mu.Unlock()
	if closed {
		return nil
	}
	if err := r.Collect(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.entries) != 0 {
		return fmt.Errorf("durable program outputs still retain this lifetime")
	}
	if r.release != nil {
		r.release()
		r.release = nil
	}
	r.ready = false
	return nil
}

// BeginProgram keeps the source token in this session lifecycle as the existing
// recorder atomically attaches source/program identities, with no fake child.
func (r *ProgramOutputRetention) BeginProgram(ctx context.Context, in toolcontract.ProgramStart, spill *tooloutput.StreamSpill, redacted bool) error {
	if r == nil || ctx == nil || spill == nil {
		return fmt.Errorf("program source retention requires actual stream")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ready || r.release == nil {
		return fmt.Errorf("program output recovery is incomplete")
	}
	var scoped bool
	if err := r.recorder.database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM invocation_receipts WHERE id=? AND session_id=? AND status='running')`, in.Version.ParentReceiptID, r.sessionID).Scan(&scoped); err != nil {
		return err
	}
	if !scoped {
		return fmt.Errorf("program source parent belongs to another session")
	}
	if r.entries[spill.RetentionClaimID()] != nil {
		return fmt.Errorf("program source claim is already owned")
	}
	release, err := r.resources.ReserveProgramState(ctx, 512+int64(len(spill.RetentionClaimID())+len(in.Version.ProgramID))*2)
	if err != nil {
		return err
	}
	if release == nil {
		return fmt.Errorf("program source lifetime admission returned no lease")
	}
	entry := r.ownSpill(spill, release)
	body, err := r.recorder.BeginProgramWithSource(ctx, in, spill, redacted)
	if err != nil {
		return err
	}
	entry.pending = nil
	entry.body = body
	return nil
}

func (r *ProgramOutputRetention) ownSpill(spill *tooloutput.StreamSpill, release func()) *programRetainedBody {
	entry := &programRetainedBody{reference: tooloutput.RetainedStreamReference{Blob: spill.Blob, RetentionClaimID: spill.RetentionClaimID(), InitiatingClaimID: spill.InitiatingClaimID()}, pending: spill, release: release}
	r.entries[entry.reference.RetentionClaimID] = entry
	return entry
}
