package sourcecatalog

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/scratch"
)

const structuralMemoryLimit = 32 << 20
const structuralOffsetBits = 40
const structuralOffsetMask = (uint64(1) << structuralOffsetBits) - 1

var structuralSegmentSerial atomic.Uint32

var errStructuralGenerationAddress = errors.New("structural generation address space exhausted")

type structuralSegment struct {
	bytes *structuralSegments
	refs  atomic.Int64
}

func (s *structuralSegment) retain() { s.refs.Add(1) }
func (s *structuralSegment) release() {
	if s.refs.Add(-1) == 0 {
		holds.filesystemCall()
		_ = s.bytes.Close()
	}
}

// A generation shares sealed segments and a persistent directory index.
type structuralGeneration struct {
	id                  int64
	complete            bool
	directories         structuralDirectoryIndex
	segments            map[uint32]*structuralSegment
	encodedBytes        int64
	copyBudget          int64
	copyPlan            scratch.CatalogCopy
	compactionDebtBytes int64
	verifiedEpoch       repochange.Epoch
	// recorded is the modification time of the checkpoint file this
	// generation was loaded from, on the filesystem's own clock.
	recorded time.Time
}

func (g *structuralGeneration) close() {
	for _, segment := range g.segments {
		segment.release()
	}
}

func (g *structuralGeneration) Read(ctx context.Context, id uint64) (pagedview.RangePage[TreeItem], error) {
	segment := g.segments[uint32(id>>structuralOffsetBits)]
	if segment == nil {
		return pagedview.RangePage[TreeItem]{}, pagedview.ErrMissing
	}
	body, err := segment.bytes.Read(ctx, id&structuralOffsetMask)
	if err != nil {
		return pagedview.RangePage[TreeItem]{}, err
	}
	return decodeRangePage(body)
}
func (*structuralGeneration) Write(context.Context, uint64, pagedview.RangePage[TreeItem]) (uint64, error) {
	return 0, errors.New("published structure is immutable")
}
func (*structuralGeneration) Delete(context.Context, uint64) error {
	return errors.New("published structure is immutable")
}

type structuralBuilder struct {
	policy         walkPolicy
	metrics        *structuralMetrics
	base           *structuralGeneration
	comparison     *structuralGeneration
	directories    *structuralDirectoryWorkspace
	writer         *structuralSegmentWriter
	cache          *pagedview.Cache[uint64, pagedview.RangePage[TreeItem]]
	directoryPages *structuralDirectoryPages
	finalized      bool
	reverseMerged  bool
	coverage       func(context.Context, *structuralBuilder) error
	extra          map[uint32]*structuralSegment
	rebased        []*GenerationPin
	ownedBases     []*structuralGeneration
}

func newStructuralBuilder(store *indexStore, base *structuralGeneration) (*structuralBuilder, error) {
	writer, err := newStructuralSegmentWriter(filepath.Dir(store.structureFile), structuralMemoryLimit)
	if err != nil {
		return nil, err
	}
	b := &structuralBuilder{policy: store.walkPolicy(), metrics: store.structuralMetrics(), base: base, comparison: base, writer: writer,
		cache: pagedview.NewCache[uint64, pagedview.RangePage[TreeItem]](256, 4<<20)}
	var previous structuralDirectoryIndex
	if base != nil {
		previous = base.directories
	}
	b.directories, err = newStructuralDirectoryWorkspace(filepath.Dir(store.structureFile), previous)
	if err != nil {
		_ = writer.Close()
		return nil, err
	}
	b.directoryPages = newStructuralDirectoryPages(b, b)
	return b, nil
}

func (b *structuralBuilder) close() {
	_ = b.directories.Close()
	_ = b.writer.Close()
	for _, segment := range b.extra {
		segment.release()
	}
	for _, pin := range b.rebased {
		pin.Release()
	}
	for _, base := range b.ownedBases {
		base.close()
	}
}
func (g *structuralGeneration) readRecord(ctx context.Context, id uint64) ([]byte, error) {
	segment := g.segments[uint32(id>>structuralOffsetBits)]
	if segment == nil {
		return nil, pagedview.ErrMissing
	}
	return segment.bytes.Read(ctx, id&structuralOffsetMask)
}

func (b *structuralBuilder) readRecord(ctx context.Context, id uint64) ([]byte, error) {
	body, err := b.writer.Read(ctx, id)
	if err == nil || !errors.Is(err, pagedview.ErrMissing) {
		return body, err
	}
	if segment := b.extra[uint32(id>>structuralOffsetBits)]; segment != nil {
		return segment.bytes.Read(ctx, id&structuralOffsetMask)
	}
	if b.base != nil {
		return b.base.readRecord(ctx, id)
	}
	return nil, pagedview.ErrMissing
}

func (b *structuralBuilder) writeRecord(ctx context.Context, body []byte) (uint64, error) {
	id, err := b.writer.Append(ctx, body)
	if err == nil && b.metrics != nil {
		b.metrics.encodedBytes.Add(int64(len(body)))
	}
	return id, err
}

func (b *structuralBuilder) Read(ctx context.Context, id uint64) (pagedview.RangePage[TreeItem], error) {
	if page, ok := b.cache.Get(id); ok {
		return page, nil
	}
	body, err := b.readRecord(ctx, id)
	if err != nil {
		return pagedview.RangePage[TreeItem]{}, err
	}
	page, err := decodeRangePage(body)
	if err == nil {
		b.cache.Put(id, page, rangePageBytes(page))
	}
	return page, err
}
func (b *structuralBuilder) Write(ctx context.Context, _ uint64, page pagedview.RangePage[TreeItem]) (uint64, error) {
	body, err := encodeRangePage(page)
	if err != nil {
		return 0, err
	}
	id, err := b.writeRecord(ctx, body)
	if err != nil {
		return 0, err
	}
	b.cache.Put(id, page, rangePageBytes(page))
	return id, nil
}
func (*structuralBuilder) Delete(context.Context, uint64) error { return nil }
func (b *structuralBuilder) children(ctx context.Context, dir string) (*pagedview.RangeIndex[TreeItem], DirectoryObservation, error) {
	directory, _, err := b.directories.Get(ctx, dir)
	return &pagedview.RangeIndex[TreeItem]{Store: b, Root: directory.page}, directory.observation, err
}
func (b *structuralBuilder) save(ctx context.Context, index *pagedview.RangeIndex[TreeItem], observation DirectoryObservation) error {
	return b.directories.Set(ctx, observation.Path, structuralDirectory{page: index.Root, observation: observation})
}
func (b *structuralBuilder) seal(ctx context.Context, id int64) (*structuralGeneration, error) {
	if id < 0 || id >= headGeneration {
		return nil, errStructuralGenerationAddress
	}
	children, observation, err := b.children(ctx, ".")
	if err != nil {
		return nil, err
	}
	pending, err := directoryUnresolved(ctx, children, stateOf(observation))
	if err != nil {
		return nil, err
	}
	index, err := b.directories.freeze(ctx, b.directoryPages)
	if err != nil {
		return nil, err
	}
	frozen, err := b.writer.Freeze()
	if err != nil {
		return nil, err
	}
	g := &structuralGeneration{id: id, complete: pending == 0, directories: index, segments: make(map[uint32]*structuralSegment)}
	if b.base != nil {
		g.compactionDebtBytes = b.base.compactionDebtBytes + b.writer.TotalBytes()
		for key, segment := range b.base.segments {
			segment.retain()
			g.segments[key] = segment
		}
	}
	for key, segment := range b.extra {
		if _, found := g.segments[key]; !found {
			segment.retain()
			g.segments[key] = segment
		}
	}
	for key, segment := range frozen {
		if _, found := g.segments[key]; found {
			segment.release()
			continue
		}
		g.segments[key] = segment
	}
	for _, segment := range g.segments {
		g.encodedBytes += segment.bytes.Bytes()
	}
	g.directories.store = newStructuralDirectoryPages(g, nil)
	if b.metrics != nil {
		b.metrics.boundaryEncodes.Add(1)
	}
	return g, nil
}

var structuralObservationSerial atomic.Int64

func (b *structuralBuilder) item(ctx context.Context, node indexNode) (pagedview.RangeItem[TreeItem], error) {
	kind := "file"
	if node.isDir {
		kind = "directory"
	}
	boundary := node.isDir && b.policy.boundaryDir(node.path) != ""
	baseline := TreeRowFingerprint(node.path, kind, node.isSymlink, boundary, "")
	item := pagedview.RangeItem[TreeItem]{Key: DirectoryOrder(node.name, node.isDir), Value: TreeItem{Path: node.path, Symlink: node.isSymlink},
		Weight: 1, Fingerprint: baseline, BaselineFingerprint: baseline}
	if !node.isDir || node.isSymlink || boundary {
		return item, nil
	}
	index, observation, err := b.children(ctx, node.path)
	if err != nil {
		return item, err
	}
	state := stateOf(observation)
	item.Unresolved = 1
	if !state.Listed {
		return item, nil
	}
	size, err := index.Extent(ctx)
	if err != nil {
		return item, err
	}
	body, err := DirectoryBodyFingerprint(ctx, index, node.path, state, true)
	if err != nil {
		return item, err
	}
	item.Fingerprint = TreeRowFingerprint(node.path, kind, false, true, "").Combine(body)
	item.Weight += directoryBodyRows(state, size)
	item.Unresolved, err = directoryUnresolved(ctx, index, state)
	return item, err
}

// Each directory starts with an empty child range, retaining valid descendant records.
func (b *structuralBuilder) observe(ctx context.Context, listing directoryDiscovery) error {
	b.finalized = false
	observation := listing.observation
	dir := observation.Path
	index, previous, err := b.children(ctx, dir)
	if err != nil {
		return err
	}
	flags, err := b.directories.Flags(ctx, dir)
	if err != nil {
		return err
	}
	if flags&directoryStarted == 0 {
		index.Root = 0
		observation.Sequence = structuralObservationSerial.Add(1)
		observation.FirstListed = observation.Sequence
		if err := b.directories.UpdateFlags(ctx, dir, directoryDirty|directoryRepair|directoryStarted|directoryBranchesKnown, directoryHasBranches); err != nil {
			return err
		}
	} else {
		observation.Sequence, observation.FirstListed = previous.Sequence, previous.FirstListed
	}
	if err := b.directories.UpdateFlags(ctx, dir, directoryRepair, 0); err != nil {
		return err
	}
	observation.Observed = time.Now()
	items := make([]pagedview.RangeItem[TreeItem], 0, len(listing.nodes))
	for _, node := range listing.nodes {
		if node.isDir && !node.isSymlink {
			if err := b.directories.UpdateFlags(ctx, dir, directoryHasBranches, 0); err != nil {
				return err
			}
		}
		item, err := b.item(ctx, node)
		if err != nil {
			return err
		}
		item.Value.Sequence = observation.Sequence
		items = append(items, item)
	}
	if err := index.SetBatch(ctx, items); err != nil {
		return err
	}
	if err := b.save(ctx, index, observation); err != nil {
		return err
	}
	if observation.Complete {
		return b.revalidate(ctx, dir)
	}
	return nil
}
