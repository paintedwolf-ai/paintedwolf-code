package repochange

import (
	"context"
	"errors"
	"hash/maphash"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/observability"
)

// maxAuditedEntries bounds the memory one root's audit may retain. A larger
// tree is reconciled in full at each audit instead of being compared.
const maxAuditedEntries = 200_000

// auditSlot lets one root walk at a time, so many open roots do not walk together.
var auditSlot = make(chan struct{}, 1)

var (
	auditStampSeed    = maphash.MakeSeed()
	errAuditTooLarge  = errors.New("tree exceeds the audited entry limit")
	errAuditWatchDone = errors.New("watch closed during the audit")
)

// deliveryAudit bounds how long a silently lost event can leave observers
// stale. Some platform streams, FSEvents among them, can drop events without
// reporting it, so the audit compares the tree with the state observers were
// last told about and announces what differs.
type deliveryAudit struct {
	ticker *time.Ticker
	// requests runs an audit on demand and closes the channel it was sent.
	requests chan chan struct{}

	mu      sync.Mutex
	running bool
	// told maps root-relative paths to their last announced state; nil until
	// the first audit records it.
	told map[string]uint64
}

// newDeliveryAudit schedules audits for a stream that cannot prove delivery
// and returns nil for one that can.
func newDeliveryAudit(stream PlatformWatcher) *deliveryAudit {
	proves := PlatformBarrierOrdered
	if declared, ok := stream.(deliveryProvingWatcher); ok {
		proves = declared.ProvesDelivery()
	}
	if proves {
		return nil
	}
	return &deliveryAudit{ticker: time.NewTicker(CoverageRevalidationInterval), requests: make(chan chan struct{})}
}

// schedule returns the loop's audit channels; both are nil without an audit.
func (a *deliveryAudit) schedule() (<-chan time.Time, <-chan chan struct{}) {
	if a == nil {
		return nil, nil
	}
	return a.ticker.C, a.requests
}

func (a *deliveryAudit) stop() {
	if a != nil {
		a.ticker.Stop()
	}
}

// AuditRootForTest audits root's watch now and returns once observers have
// been told what differs.
func AuditRootForTest(ctx context.Context, root string) error {
	r := processWatchers()
	r.mu.Lock()
	w := r.byDir[canonicalDir(root)]
	r.mu.Unlock()
	if w == nil || w.audit == nil {
		return errors.New("root has no audited watch")
	}
	delivered := make(chan struct{})
	select {
	case w.audit.requests <- delivered:
	case <-w.done:
		return errAuditWatchDone
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-delivered:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *deliveryAudit) begin() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		return false
	}
	a.running = true
	return true
}

func (a *deliveryAudit) end() {
	a.mu.Lock()
	a.running = false
	a.mu.Unlock()
}

// announced records the state an event is about to make observers read.
func (a *deliveryAudit) announced(rel string, info fs.FileInfo, err error) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.told == nil:
	case err == nil:
		a.told[rel] = auditStamp(info)
	case errors.Is(err, fs.ErrNotExist):
		delete(a.told, rel)
	}
}

// settle adopts current and returns the changes observers were not told about.
// Without an earlier state, or with a nil current, they must reconcile in full.
func (a *deliveryAudit) settle(current map[string]uint64) []WorktreeChange {
	a.mu.Lock()
	defer a.mu.Unlock()
	told := a.told
	a.told = current
	if told == nil || current == nil {
		return []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}
	}
	var missed []WorktreeChange
	for rel, stamp := range current {
		if previous, known := told[rel]; !known {
			missed = append(missed, WorktreeChange{Path: rel, Kind: WorktreeChangeStructural})
		} else if previous != stamp {
			missed = append(missed, WorktreeChange{Path: rel, Kind: WorktreeChangeUnknown})
		}
	}
	for rel := range told {
		if _, exists := current[rel]; !exists {
			missed = append(missed, WorktreeChange{Path: rel, Kind: WorktreeChangeStructural})
		}
	}
	return missed
}

// startAudit repairs what the watch may have missed. Ref surfaces are compared
// on the watch loop, which owns their registration; the tree is walked beside it.
// It closes finished, when given, once the audit ends.
func (w *worktreeWatcher) startAudit(ctx context.Context, finished chan struct{}) {
	done := func() {
		if finished != nil {
			close(finished)
		}
	}
	if !w.audit.begin() {
		done()
		return
	}
	w.refs.reconcile(ctx, w.addRefDir)
	if w.isCredentialRegistered() {
		// The audit does not enter directories only credential discovery reads,
		// so the next admission validates them.
		w.bumpLossEpoch()
	}
	auditCtx, finish, err := w.refs.work.Begin(ctx)
	if err != nil {
		w.audit.end()
		done()
		return
	}
	go func() {
		defer done()
		defer finish()
		defer w.audit.end()
		w.auditDelivery(auditCtx)
	}()
}

func (w *worktreeWatcher) auditDelivery(ctx context.Context) {
	select {
	case auditSlot <- struct{}{}:
		defer func() { <-auditSlot }()
	case <-w.done:
		return
	case <-ctx.Done():
		return
	}
	current, err := w.walkAudited(ctx)
	if errors.Is(err, errAuditWatchDone) || ctx.Err() != nil {
		return
	}
	if err != nil {
		if !w.verifyRootHealth() {
			return
		}
		slog.DebugContext(ctx, "worktree audit could not compare the tree; reconciling in full",
			"root_hash", observability.OpaqueRootHash(w.root), "err_class", watchErrorClass(err))
		current = nil
	}
	missed := w.audit.settle(current)
	if len(missed) == 0 {
		return
	}
	delivered := w.debounce.NotifyWorktreeChangesWithCause(ctx, w.root, missed, SourceWatcher, CauseDeliveryAudit)
	if delivered == nil {
		return
	}
	select {
	case <-delivered:
	case <-w.done:
	}
}

// walkAudited records every entry whose events reach observers. It follows
// the event path's own scope: boundary, private and Git directories are not entered.
func (w *worktreeWatcher) walkAudited(ctx context.Context) (map[string]uint64, error) {
	entries := map[string]uint64{}
	pending := []string{"."}
	for len(pending) > 0 {
		select {
		case <-w.done:
			return nil, errAuditWatchDone
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		abs := filepath.Join(w.root, filepath.FromSlash(dir))
		children, err := os.ReadDir(abs)
		if err != nil {
			if dir != "." && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission)) {
				continue
			}
			return nil, err
		}
		private := NewPrivateDirectoryFilter(abs)
		for _, child := range children {
			if child.Name() == ".git" || private.Contains(child.Name()) {
				continue
			}
			info, err := child.Info()
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if len(entries) >= maxAuditedEntries {
				return nil, errAuditTooLarge
			}
			rel := path.Join(dir, child.Name())
			entries[rel] = auditStamp(info)
			if info.IsDir() && w.scope.BoundaryDir(rel) == "" {
				pending = append(pending, rel)
			}
		}
	}
	return entries, nil
}

// auditStamp identifies one entry's state. A directory's own times move with
// its children, which are compared themselves.
func auditStamp(info fs.FileInfo) uint64 {
	observed := fspath.ObserveFile(info)
	state := struct {
		observed fspath.FileObservation
		mode     fs.FileMode
		modified int64
	}{observed: observed, mode: info.Mode()}
	if info.IsDir() {
		state.observed = fspath.FileObservation{Identity: observed.Identity}
	} else {
		state.modified = info.ModTime().UnixNano()
		state.observed.Size = info.Size()
	}
	return maphash.Comparable(auditStampSeed, state)
}
