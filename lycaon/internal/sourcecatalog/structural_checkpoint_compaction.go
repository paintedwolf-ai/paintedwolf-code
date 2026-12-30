package sourcecatalog

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/scratch"
)

const (
	structuralCompactionDebtBytes = 256 << 20
	structuralCompactionDebtRatio = 4
	// Each publication adds a segment its successors inherit, and a spilled one
	// holds a descriptor while any generation names it. Debt cannot see that:
	// small deltas stay under the floor while lengthening every page read.
	structuralCompactionSegments = 96
	maxPublishedSegments         = 128
	// Directories a compaction absorbs after its copy. Past this the root is
	// moving faster than the copy runs, and the next checkpoint starts fresh.
	structuralCompactionCatchUp = 8192
)

// structuralCompactionDue reports whether a generation has earned a rewrite.
func structuralCompactionDue(g *structuralGeneration) bool {
	if len(g.segments) >= structuralCompactionSegments {
		return true
	}
	return g.compactionDebtBytes >= structuralCompactionDebtBytes &&
		g.compactionDebtBytes >= g.encodedBytes/structuralCompactionDebtRatio
}

// compactCheckpointPin rewrites the pinned generation into fresh segments
// through the store's shared compaction.
func (s *indexStore) compactCheckpointPin(ctx context.Context, pin *GenerationPin) (*GenerationPin, error) {
	s.mu.Lock()
	requested := s.pressureGeneration == pin.Generation && pin.Generation != 0
	s.mu.Unlock()
	if !requested && !structuralCompactionDue(pin.value) {
		return nil, nil
	}
	if pin.Generation >= headGeneration-1 {
		return nil, pagedview.ErrBudget
	}
	return s.compaction.compact(ctx, s, pin, false)
}

// run executes one whole-tree compaction and installs it as head.
// Copying a tree outlasts the interval between publications, so proactive
// compactions copy unfenced and freeze only for catch-up and install.
func (c *sharedCompaction) run(ctx context.Context, s *indexStore, pin *GenerationPin, freezeBeforeCopy bool) (int64, error) {
	if pin.Generation >= headGeneration-1 {
		return 0, pagedview.ErrBudget
	}
	if m := s.structuralMetrics(); m != nil {
		m.compactionAttempts.Add(1)
	}
	var thaw func()
	defer func() {
		if thaw != nil {
			thaw()
		}
	}()
	var err error
	if freezeBeforeCopy || len(pin.value.segments) >= maxPublishedSegments-1 {
		thaw, err = s.freezeStructurePublication(ctx)
		if err != nil {
			return 0, err
		}
	}
	work, err := newStructuralCompaction(ctx, s, pin.value)
	if err != nil {
		return 0, err
	}
	defer work.close()
	if thaw == nil {
		thaw, err = s.freezeStructurePublication(ctx)
		if err != nil {
			return 0, err
		}
	}
	caught, err := work.catchUp(ctx)
	if err != nil {
		return 0, err
	}
	if !caught {
		if m := s.structuralMetrics(); m != nil {
			m.compactionDeclines.Add(1)
		}
		// The root moved wider than one catch-up absorbs. The next checkpoint
		// compacts from a newer generation rather than holding publication open.
		slog.DebugContext(ctx, "structural compaction outrun", "root", s.root.ID, "generation", pin.Generation)
		return 0, nil
	}
	source := work.source
	compacted, err := work.seal(ctx)
	if err != nil {
		return 0, err
	}
	compacted.id = source.id + 1
	release, err := s.acquirePublicationGate(ctx)
	if err != nil {
		compacted.close()
		return 0, err
	}
	replacement, err := s.installCompaction(ctx, source, compacted)
	release()
	if thaw != nil {
		thaw()
		thaw = nil
	}
	if err != nil || replacement == nil {
		return 0, err
	}
	gen := replacement.Generation
	replacement.Release()
	s.stores.Directories.navigationChanged(s.root)
	return gen, nil
}

// installCompaction publishes a compacted generation under the publication gate
// the caller already holds, so the head it was caught up to is still head.
func (s *indexStore) installCompaction(ctx context.Context, expected, compacted *structuralGeneration) (*GenerationPin, error) {
	s.mu.Lock()
	if s.structure != expected || s.checkpoint.Drained() || s.pins.drained || ctx.Err() != nil {
		s.mu.Unlock()
		if m := s.structuralMetrics(); m != nil {
			m.compactionDeclines.Add(1)
		}
		compacted.close()
		return nil, ctx.Err()
	}
	releases := s.installStructureLocked(compacted)
	s.pins.held[compacted.id] = &generationPin{count: 1, value: compacted}
	replacement := &GenerationPin{store: s, Generation: compacted.id, value: compacted}
	s.mu.Unlock()
	releases.run()
	if m := s.structuralMetrics(); m != nil {
		m.compactionInstalls.Add(1)
	}
	return replacement, nil
}

// structuralCompaction is a whole-tree copy that absorbs later publications
// before it lands. Its builder has no base, so the sealed generation names only
// segments it wrote itself.
type structuralCompaction struct {
	store     *indexStore
	builder   *structuralBuilder
	workspace *structuralCheckpointWorkspace
	escrow    *scratch.CatalogReservation
	borrowed  *structuralGeneration
	pin       *GenerationPin
	source    *structuralGeneration
}

// newStructuralCompaction copies source. The caller keeps source alive for the
// copy; a later catch-up takes its own pin on whatever it advances to.
func newStructuralCompaction(ctx context.Context, store *indexStore, source *structuralGeneration) (*structuralCompaction, error) {
	work := &structuralCompaction{store: store, source: source}
	ready := false
	var err error
	defer func() {
		if !ready {
			work.close()
		}
	}()
	store.mu.Lock()
	// Only the published head can lend its guarantee. A foreground candidate
	// can outlive this work after sealing and before its publication decision.
	if store.structure == source {
		work.escrow = store.copySpace.TakeCopy(source.copyPlan)
		work.borrowed = store.structure
	}
	store.mu.Unlock()
	if work.builder, err = newStructuralBuilder(store, nil); err != nil {
		return nil, err
	}
	work.builder.writer.escrow = work.escrow
	work.builder.directories.budget.source = work.escrow
	if work.workspace, err = openStructuralCheckpointWorkspace(ctx, work.escrow); err != nil {
		return nil, err
	}
	copier := structuralGenerationCopy{writer: work.builder, directoryPages: work.builder.directoryPages, workspace: work.workspace}
	root, err := copier.directory(ctx, source, source.directories.root, 0)
	if err != nil {
		return nil, err
	}
	index := structuralDirectoryIndex{root: root, count: source.directories.count, store: work.builder.directoryPages}
	work.builder.directories.base = index
	work.builder.directories.count = index.count
	work.builder.directories.cached, work.builder.directories.cachedValid = index, true
	ready = true
	return work, nil
}

// catchUp copies directories that changed between the copied generation and
// head into the same fresh segments. Page ids are unique across the process, so
// the copy memo carries over and only genuinely new pages are written.
func (w *structuralCompaction) catchUp(ctx context.Context) (bool, error) {
	current, err := w.store.retainGeneration(headGeneration, true)
	if err != nil {
		return false, err
	}
	release := true
	defer func() {
		if release {
			current.Release()
		}
	}()
	if current.value == w.source {
		return true, nil
	}
	copier := structuralGenerationCopy{writer: w.builder, directoryPages: w.builder.directoryPages, workspace: w.workspace}
	err = visitDirectoryIndexDiff(ctx, w.source.directories, current.value.directories, structuralCompactionCatchUp,
		func(key string, _ bool, _ structuralDirectory, newFound bool, value structuralDirectory) error {
			if !newFound {
				if err := w.builder.directories.DeleteSubtree(ctx, key); err != nil && !errors.Is(err, pagedview.ErrMissing) {
					return err
				}
				return nil
			}
			page, err := copier.page(ctx, current.value, value.page, 0)
			if err != nil {
				return err
			}
			value.page = page
			return w.builder.directories.Set(ctx, key, value)
		})
	if errors.Is(err, errStructuralMergeUnavailable) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if w.pin != nil {
		w.pin.Release()
	}
	w.pin, w.source = current, current.value
	release = false
	return true, nil
}

func (w *structuralCompaction) seal(ctx context.Context) (*structuralGeneration, error) {
	g, err := w.builder.seal(ctx, w.source.id)
	if err == nil {
		g.verifiedEpoch = w.source.verifiedEpoch
	}
	return g, err
}

func (w *structuralCompaction) close() {
	defer func() {
		if w.escrow != nil {
			w.store.mu.Lock()
			if !w.store.pins.drained && w.store.structure == w.borrowed && w.borrowed != nil {
				w.store.copySpace.RestoreCopy(w.escrow)
			}
			w.store.mu.Unlock()
			w.escrow.Close()
			w.escrow = nil
		}
	}()
	if w.builder != nil {
		w.builder.close()
		w.builder = nil
	}
	if w.workspace != nil {
		_ = w.workspace.close()
		w.workspace = nil
	}
	if w.pin != nil {
		w.pin.Release()
		w.pin = nil
	}
}
