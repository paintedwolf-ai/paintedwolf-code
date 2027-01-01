package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// FaultStage identifies a deterministic fault-injection boundary in the publication transaction.
type FaultStage string

const (
	FaultAfterBarrier       FaultStage = "after_barrier"
	FaultAfterBlobWrite     FaultStage = "after_blob_write"
	FaultBeforeManifestSync FaultStage = "before_manifest_sync"
	FaultOnRetentionCommit  FaultStage = "on_retention_commit"
)

// BarrierCallbacks hooks the adapter's barrier, retention, and fault injection.
type BarrierCallbacks struct {
	AcquireAdapterBarrier func(ctx context.Context) (layeredfs.BarrierToken, func() error, error)
	CommitRetention       func(ctx context.Context, checkpointID string, blobs []string, gitObjects []string) error
	FaultInjector         func(stage FaultStage) error
}

// PublisherConfig configures a checkpoint Publisher for a worker view.
type PublisherConfig struct {
	Core               *layeredfs.Core
	Store              *Store
	WorkerID           string
	TaskID             string
	ProjectID          string
	SourceGeneration   string
	SelectedRoots      []layeredfs.RootSpec
	ParentCheckpoints  []string
	MaxCheckpointFiles int
	MaxCheckpointBytes int64
	Callbacks          BarrierCallbacks
}

// PublishRequest describes a request to capture and publish a durable checkpoint.
type PublishRequest struct {
	CheckpointID string
	// ContentDigest, when set, is what CheckpointID stood for: other content is not published under it.
	ContentDigest      string
	Trigger            TriggerKind
	CommandID          string
	BatchID            string
	SourceObservations []SourceObservation
	PrivateGit         PrivateGitSnapshot
	// HoldGit, when set, gives PrivateGit. It reads the repositories while the view is held, so that they
	// match the files. left are the view's changes that are no files of the result, such as those below
	// .git. What it returns runs after the hold: with keep it retains what was read and returns
	// it, otherwise it only gives the reading up.
	HoldGit        func(ctx context.Context, left []layeredfs.ChangeEntry) (finish func(ctx context.Context, keep bool) (PrivateGitSnapshot, error), err error)
	CandidateBases map[layeredfs.QualifiedPath][]layeredfs.BaseCapture
	// ParentCheckpoints, when non-empty, overrides the publisher's prepared
	// parent chain (for example, chaining a later round on the same lane onto
	// its prior settled checkpoint).
	ParentCheckpoints []string
	CommitRetention   func(ctx context.Context, checkpointID string, blobs []string, gitObjects []string) error
	FaultInjector     func(stage FaultStage) error
}

// PublishResult reports the published manifest and the number of coalesced requests it satisfied.
type PublishResult struct {
	Manifest       Manifest
	CoalescedCount int
}

type pendingPublish struct {
	req  PublishRequest
	done chan publishOutcome
}

type publishOutcome struct {
	res PublishResult
	err error
}

// Publisher executes the 4-step checkpoint publication transaction with request coalescing.
type Publisher struct {
	cfg    PublisherConfig
	seq    atomic.Uint64
	mu     sync.Mutex
	active bool
	queue  []*pendingPublish
}

// NewPublisher creates a checkpoint Publisher bound to a layeredfs.Core and Store.
func NewPublisher(cfg PublisherConfig) (*Publisher, error) {
	if cfg.Core == nil || cfg.Store == nil {
		return nil, fmt.Errorf("checkpoint: Core and Store are required")
	}
	if cfg.WorkerID == "" || cfg.ProjectID == "" {
		return nil, fmt.Errorf("checkpoint: WorkerID and ProjectID are required")
	}
	return &Publisher{cfg: cfg}, nil
}

// Publish executes or coalesces a durable 4-step checkpoint publication transaction.
func (p *Publisher) Publish(ctx context.Context, req PublishRequest) (PublishResult, error) {
	if req.Trigger == "" {
		req.Trigger = TriggerExplicitCapture
	}
	item := &pendingPublish{req: req, done: make(chan publishOutcome, 1)}
	p.mu.Lock()
	p.queue = append(p.queue, item)
	if p.active {
		p.mu.Unlock()
		select {
		case out := <-item.done:
			return out.res, out.err
		case <-ctx.Done():
			return PublishResult{}, ctx.Err()
		}
	}
	p.active = true
	p.mu.Unlock()

	//nolint:contextcheck // A coalesced batch must not borrow one waiting caller's actor context.
	go p.drainLoop() // #nosec G118 -- Publication owns queued results beyond caller cancellation.

	select {
	case out := <-item.done:
		return out.res, out.err
	case <-ctx.Done():
		return PublishResult{}, ctx.Err()
	}
}

func (p *Publisher) drainLoop() {
	for {
		p.mu.Lock()
		if len(p.queue) == 0 {
			p.active = false
			p.mu.Unlock()
			return
		}
		first := p.queue[0]
		batch := []*pendingPublish{first}
		var rest []*pendingPublish
		for _, item := range p.queue[1:] {
			if sameBatchIdentity(first.req, item.req) {
				batch = append(batch, item)
			} else {
				rest = append(rest, item)
			}
		}
		p.queue = rest
		p.mu.Unlock()

		res, err := p.executeBatch(context.Background(), batch)
		for _, waiter := range batch {
			waiter.done <- publishOutcome{res: res, err: err}
		}
	}
}

func sameBatchIdentity(a, b PublishRequest) bool {
	return a.CheckpointID == b.CheckpointID && a.ContentDigest == b.ContentDigest
}

func (p *Publisher) executeBatch(ctx context.Context, batch []*pendingPublish) (res PublishResult, retErr error) {
	merged := mergeBatchRequests(p, batch)
	cb := p.cfg.Callbacks
	inject := func(stage FaultStage) error {
		if merged.FaultInjector != nil {
			if err := merged.FaultInjector(stage); err != nil {
				return err
			}
		}
		if cb.FaultInjector != nil {
			return cb.FaultInjector(stage)
		}
		return nil
	}

	// A checkpoint that is not published leaves nothing behind.
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, p.cfg.Store.discardUnpublished(merged.CheckpointID))
		}
	}()

	// Step 1: Read the view while its writes are held.
	view, err := p.captureHeldView(ctx, merged, inject)
	if err != nil {
		return PublishResult{}, err
	}
	defer view.blobs.discard()
	if view.finishGit != nil {
		if merged.PrivateGit, err = view.finishGit(ctx, true); err != nil {
			return PublishResult{}, err
		}
	}

	// Step 2: Flush the contents, enforce limits and stage the manifest. Writes go on meanwhile.
	manifest, retainedBlobs, err := p.stageCheckpoint(merged, batch, view, inject)
	if err != nil {
		return PublishResult{}, err
	}

	// Step 3: Atomically publish retention references and the checkpoint manifest.
	if err := p.commitRetentionAndPublish(ctx, manifest, retainedBlobs, merged.CommitRetention, inject); err != nil {
		return PublishResult{}, err
	}

	return PublishResult{Manifest: manifest, CoalescedCount: len(batch)}, nil
}

// captureHeldView flushes the view, holds its changes through the adapter barrier and reads the view and
// its repositories. It releases the barrier on every path. What was read counts only if the
// barrier held throughout.
func (p *Publisher) captureHeldView(ctx context.Context, req PublishRequest, inject func(FaultStage) error) (capturedView, error) {
	var (
		token   layeredfs.BarrierToken
		release func() error
		err     error
	)
	if err := p.cfg.Core.FlushChangedFiles(ctx); err != nil {
		return capturedView{}, err
	}
	if acquire := p.cfg.Callbacks.AcquireAdapterBarrier; acquire != nil {
		token, release, err = acquire(ctx)
	} else {
		token, err = p.cfg.Core.BeginCheckpointBarrier(ctx)
		release = func() error { return p.cfg.Core.EndCheckpointBarrier(token) }
	}
	if err != nil {
		return capturedView{}, err
	}
	defer func() { _ = release() }()

	if err := inject(FaultAfterBarrier); err != nil {
		return capturedView{}, err
	}
	changes, left, err := p.heldChanges()
	if err != nil {
		return capturedView{}, err
	}
	var finishGit func(ctx context.Context, keep bool) (PrivateGitSnapshot, error)
	if req.HoldGit != nil {
		if finishGit, err = req.HoldGit(ctx, left); err != nil {
			return capturedView{}, err
		}
	}
	view, err := p.captureView(req, changes)
	if err == nil {
		if err = p.cfg.Core.CheckpointBarrierValid(token); err != nil {
			view.blobs.discard()
		}
	}
	if err != nil {
		if finishGit != nil {
			_, _ = finishGit(ctx, false)
		}
		return capturedView{}, err
	}
	view.finishGit = finishGit
	return view, nil
}

func (p *Publisher) commitRetentionAndPublish(
	ctx context.Context,
	m Manifest,
	blobs []string,
	reqCommitRetention func(ctx context.Context, checkpointID string, blobs []string, gitObjects []string) error,
	inject func(FaultStage) error,
) error {
	if err := inject(FaultOnRetentionCommit); err != nil {
		return fmt.Errorf("%w: %w", ErrRetentionFailed, err)
	}
	rec := RetentionRecord{
		CheckpointID: m.CheckpointID,
		Blobs:        blobs,
		GitObjects:   append([]string(nil), m.PrivateGit.RetainedObjects...),
		CommittedAt:  time.Now().UTC(),
	}
	if err := p.cfg.Store.writeRetentionRecord(rec); err != nil {
		return fmt.Errorf("%w: %w", ErrRetentionFailed, err)
	}
	commitFn := reqCommitRetention
	if commitFn == nil {
		commitFn = p.cfg.Callbacks.CommitRetention
	}
	if commitFn != nil {
		if err := commitFn(ctx, m.CheckpointID, blobs, rec.GitObjects); err != nil {
			return fmt.Errorf("%w: %w", ErrRetentionFailed, err)
		}
	}
	return p.cfg.Store.commitManifestAndLatest(m.CheckpointID)
}
