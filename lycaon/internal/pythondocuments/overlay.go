package pythondocuments

import (
	"context"
	"fmt"
	"io/fs"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

const maxSymlinkHops = 40

type nodeKind uint8

const (
	nodeFile nodeKind = iota + 1
	nodeDir
	nodeSymlink
	nodeTombstone
)

type overlayNode struct {
	mu                 sync.Mutex
	kind               nodeKind
	target             pythonruntime.CanonicalTarget
	revision           DocumentRevision
	data               []byte
	text               *Text // instead of data until the first change
	mode               fs.FileMode
	modeExplicit       bool
	accessTime         time.Time
	modTime            time.Time
	atimeExplicit      bool
	mtimeExplicit      bool
	metadataModified   bool
	metadataSeq        uint64
	metadataParentOpID string
	dev                uint64
	inode              uint64
	linkTarget         string
	createdInOverlay   bool
	contentModified    bool
	unlinked           bool
	openHandles        int
	lazyHostTarget     *pythonruntime.CanonicalTarget
	// host is where this file or folder stood when the program found it, and
	// stays the same through every rename. Nil means the program created it.
	host *pythonruntime.CanonicalTarget
	// named marks a host entry that the program itself renamed or moved, not one
	// that came along with its folder.
	named bool
	// materialized marks a folder whose whole content is in the overlay, so
	// what stands at its path on the host no longer shows through.
	materialized     bool
	mutationSeq      uint64
	parentOpID       string
	writeOriginFrame *pythonruntime.DeclaredFrame
	flushCloseFrame  *pythonruntime.DeclaredFrame
	hostPath         string
	keptHostContent  bool
	origin           evidence.ExternalContent
	originTracked    bool
}

// untouched returns where a host entry stood that the program neither changed
// nor moved by its name. It is nil for the program's own entries.
func (n *overlayNode) untouched() *pythonruntime.CanonicalTarget {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.named || n.contentModified || n.metadataModified {
		return nil
	}
	return n.host
}

func (n *overlayNode) size() int64 {
	if n.text != nil {
		return n.text.Size()
	}
	return int64(len(n.data))
}

// load brings the text into memory, where it can change, and returns any
// displaced file-backed text for the caller to release through the adapter
// after dropping n.mu.
func (n *overlayNode) load() (*Text, pythonruntime.Errno) {
	if n.text == nil {
		return nil, pythonruntime.ErrnoSuccess
	}
	data, err := n.text.Bytes()
	if err != nil {
		return nil, pythonruntime.ErrnoEIO
	}
	old := n.text
	n.data, n.text = data, nil
	return old, pythonruntime.ErrnoSuccess
}

// OverlayConfig configures an OverlayAdapter for one Portable Python execution.
// Reached-operation admission is owned exclusively by PY02's WorkspaceSysFS,
// which passes its operation ID via pythonruntime.WithParentOperationID(ctx, opID).
type OverlayConfig struct {
	ExecutionID string
	Store       DocumentStore
	Roots       []RootSpec
	CWD         string
	Evidence    EvidenceSink
	// ReadRules may be nil: no rule holds a file.
	ReadRules ReadRules
	Now       func() time.Time
	// BlockedPaths lists guest paths blocked due to same-path collisions.
	BlockedPaths []string
	// SharedTempPath is the untracked shared temp directory (session scratch/.tmp)
	// excluded from document overlay access even through an enclosing root.
	SharedTempPath string
	// ReadOnlyFiles optionally populates immutable NamespaceRuntime and
	// NamespacePackages entries keyed by CanonicalKey.
	ReadOnlyFiles map[CanonicalKey][]byte
}

// OverlayAdapter implements pythonruntime.WorkspaceAdapter with per-program
// overlay visibility, canonical earliest-base revision pinning, multi-root
// path resolution, scratch isolation, and clean-success host settlement.
type OverlayAdapter struct {
	executionID string
	store       DocumentStore
	evidence    EvidenceSink
	hostContent hostContent
	now         func() time.Time

	mounts  *mountTable
	cwd     string
	roFiles map[CanonicalKey][]byte

	pins *RevisionPinTable

	mu          sync.Mutex
	overlay     map[CanonicalKey]*overlayNode
	readObjects map[CanonicalKey]*overlayNode
	scratch     map[CanonicalKey]*overlayNode
	removed     []*overlayNode // what the program found and deleted or replaced
	dirModTime  map[CanonicalKey]time.Time
	texts       map[*Text]struct{} // may be open files
	nextSeq     uint64
	nextOpID    uint64
	nextInode   uint64
}

var _ pythonruntime.WorkspaceAdapter = (*OverlayAdapter)(nil)

// NewOverlayAdapter constructs a fresh per-program OverlayAdapter.
func NewOverlayAdapter(cfg OverlayConfig) *OverlayAdapter {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	roFiles := make(map[CanonicalKey][]byte, len(cfg.ReadOnlyFiles))
	for k, v := range cfg.ReadOnlyFiles {
		roFiles[k] = append([]byte(nil), v...)
	}
	a := &OverlayAdapter{
		executionID: cfg.ExecutionID,
		store:       cfg.Store,
		evidence:    cfg.Evidence,
		hostContent: hostContent{rules: cfg.ReadRules},
		now:         now,
		mounts:      newMountTable(cfg),
		cwd:         cleanRelPath(cfg.CWD),
		roFiles:     roFiles,
		overlay:     make(map[CanonicalKey]*overlayNode),
		readObjects: make(map[CanonicalKey]*overlayNode),
		scratch:     make(map[CanonicalKey]*overlayNode),
		dirModTime:  make(map[CanonicalKey]time.Time),
		texts:       make(map[*Text]struct{}),
		nextInode:   100_000,
	}
	a.pins = NewRevisionPinTableWithKeyFn(now, a.mounts.canonicalKey)
	return a
}

// Pins returns the adapter's canonical earliest-base revision pin table.
func (a *OverlayAdapter) Pins() *RevisionPinTable {
	return a.pins
}

// keepTextLocked makes Close responsible for a file-backed text while a handle
// is open on it.
func (a *OverlayAdapter) keepTextLocked(text *Text) *Text {
	if text != nil && text.reopen != nil {
		a.texts[text] = struct{}{}
	}
	return text
}

func (a *OverlayAdapter) closeTextLocked(text *Text) {
	delete(a.texts, text)
	_ = text.Close()
}

func (a *OverlayAdapter) releaseTextLocked(text *Text) {
	if text == nil {
		return
	}
	_ = text.Release()
	if text.Released() {
		delete(a.texts, text)
	}
}

// Close gives up the files that the program still reads.
func (a *OverlayAdapter) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for text := range a.texts {
		a.closeTextLocked(text)
	}
}

func (a *OverlayAdapter) allocSeqLocked() uint64 {
	a.nextSeq++
	return a.nextSeq
}

func (a *OverlayAdapter) allocOpIDLocked() string {
	a.nextOpID++
	if a.executionID != "" {
		return fmt.Sprintf("%s-op-%d", a.executionID, a.nextOpID)
	}
	return fmt.Sprintf("op-%d", a.nextOpID)
}

func (a *OverlayAdapter) allocInodeLocked() uint64 {
	a.nextInode++
	return a.nextInode
}

func (a *OverlayAdapter) recordOverlayEventLocked(parentOpID, op string, target pythonruntime.CanonicalTarget, prev *pythonruntime.CanonicalTarget, bytesAffected int64, writeOrigin *pythonruntime.DeclaredFrame) {
	if a.evidence == nil {
		return
	}
	seq := a.allocSeqLocked()
	opID := a.allocOpIDLocked()
	var prevCopy *pythonruntime.CanonicalTarget
	if prev != nil {
		c := *prev
		prevCopy = &c
	}
	a.evidence.RecordOverlayEvent(OverlayEventRecord{
		ExecutionID:       a.executionID,
		OperationID:       opID,
		ParentOperationID: parentOpID,
		Sequence:          seq,
		Operation:         op,
		Target:            target,
		PreviousTarget:    prevCopy,
		BytesAffected:     bytesAffected,
		WriteOriginFrame:  writeOrigin,
		RecordedAt:        a.now().UTC(),
	})
}

// recordDocumentReadWitness records the revision witness at Open with
// BytesDeliveredToGuest = 0; subsequent GuestFile.Read calls accumulate actual
// delivered bytes and ranges against the returned operation ID.
func (a *OverlayAdapter) recordDocumentReadWitnessLocked(ctx context.Context, parentOpID string, snap DocumentSnapshot, frame *pythonruntime.DeclaredFrame) string {
	evidence.NoteProgramRead(ctx, snap.Target.RootID, snap.Target.RelPath, snap.Revision.DiskSHA256)
	if a.evidence == nil {
		return ""
	}
	opID := a.allocOpIDLocked()
	a.evidence.RecordDocumentRead(DocumentReadRecord{
		ExecutionID:           a.executionID,
		OperationID:           opID,
		ParentOperationID:     parentOpID,
		Target:                snap.Target,
		Revision:              snap.Revision,
		BytesDeliveredToGuest: 0,
		UnsavedDraft:          snap.Revision.UnsavedDraft,
		WriteOriginFrame:      frame,
		RecordedAt:            a.now().UTC(),
	})
	return opID
}

func (a *OverlayAdapter) pinHostStateLocked(ctx context.Context, target pythonruntime.CanonicalTarget, origin PinOrigin) (DocumentSnapshot, pythonruntime.Errno) {
	if target.Namespace != pythonruntime.NamespaceWorkspace {
		return DocumentSnapshot{Target: target}, pythonruntime.ErrnoENOENT
	}
	if a.store == nil {
		rev := absentDocumentRevision(target)
		a.pins.PinEarliest(target, rev, PinOriginAbsence)
		return DocumentSnapshot{Target: target, Revision: rev}, pythonruntime.ErrnoENOENT
	}
	snap, errno := a.store.ReadDocument(ctx, target)
	if errno == pythonruntime.ErrnoENOENT {
		rev := snap.Revision
		rev.Absent = true
		if rev.RootID == "" {
			rev.RootID = target.RootID
		}
		if rev.Branch == "" {
			rev.Branch = target.Branch
		}
		a.pins.PinEarliest(target, rev, PinOriginAbsence)
		return DocumentSnapshot{Target: target, Revision: rev}, pythonruntime.ErrnoENOENT
	}
	if errno == pythonruntime.ErrnoSuccess {
		a.pins.PinEarliest(snap.Target, snap.Revision, origin)
	}
	return snap, errno
}

// pinHostRevisionLocked records the host revision for target on a blind write
// and releases any open backing file on the snapshot. Absent targets are
// permitted; unreadable targets return their error.
func (a *OverlayAdapter) pinHostRevisionLocked(ctx context.Context, target pythonruntime.CanonicalTarget) pythonruntime.Errno {
	snap, errno := a.pinHostStateLocked(ctx, target, PinOriginBlindWrite)
	_ = snap.Text.Close()
	if errno == pythonruntime.ErrnoENOENT {
		return pythonruntime.ErrnoSuccess
	}
	return errno
}

// lookedLocked records what the program learned by looking for a file it has not
// changed. If it found nothing and another program then makes the file, the
// program may not replace that file.
func (a *OverlayAdapter) lookedLocked(target pythonruntime.CanonicalTarget, errno pythonruntime.Errno) {
	if _, changed := a.overlay[a.mounts.canonicalKey(target)]; changed || target.Namespace != pythonruntime.NamespaceWorkspace {
		return
	}
	if errno == pythonruntime.ErrnoENOENT {
		a.pins.PinEarliest(target, absentDocumentRevision(target), PinOriginAbsence)
	} else if errno == pythonruntime.ErrnoSuccess {
		a.pins.forgetAbsence(target)
	}
}

// dropTextLocked is called before a change that drops the text of target. If the
// program never read that text, the change is based on the state at its start.
func (a *OverlayAdapter) dropTextLocked(ctx context.Context, target pythonruntime.CanonicalTarget) pythonruntime.Errno {
	found, unread := a.pins.unread(target)
	if !unread || a.store == nil {
		return pythonruntime.ErrnoSuccess
	}
	base, err := a.store.UnreadRevision(ctx, found)
	if err != nil {
		return pythonruntime.ErrnoEIO
	}
	a.pins.rebase(target, base)
	return pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) hostExistenceLocked(ctx context.Context, target pythonruntime.CanonicalTarget) (bool, pythonruntime.Errno) {
	if target.Namespace != pythonruntime.NamespaceWorkspace {
		return false, pythonruntime.ErrnoSuccess
	}
	if pin, ok := a.pins.Get(target); ok {
		return !pin.BaseRevision.Absent, pythonruntime.ErrnoSuccess
	}
	if a.store == nil {
		return false, pythonruntime.ErrnoSuccess
	}
	_, errno := a.store.StatDocument(ctx, target)
	if errno == pythonruntime.ErrnoSuccess {
		return true, pythonruntime.ErrnoSuccess
	}
	if errno == pythonruntime.ErrnoENOENT {
		return false, pythonruntime.ErrnoSuccess
	}
	return false, errno
}
