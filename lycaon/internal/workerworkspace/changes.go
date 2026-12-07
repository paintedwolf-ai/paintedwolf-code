package workerworkspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
)

// ChangeSummary summarizes file changes and deletions for a disclosed worker workspace.
type ChangeSummary struct {
	Changed         int
	Deleted         int
	UnmappedChanges int
}

// FileChangeMark describes a single changed file in a worker workspace.
type FileChangeMark struct {
	Kind        workspace.WorkerChangeKind
	RenamedFrom string
}

// RootPath identifies a path under one captured root of a worker workspace.
type RootPath struct {
	RootID string
	Path   string
}

// ChangeMarks is an immutable snapshot of structured change marks for a
// disclosed worker workspace (D11).
type ChangeMarks struct {
	Files       map[RootPath]FileChangeMark
	Dirs        map[RootPath]bool
	Summary     ChangeSummary
	Unavailable bool
	Ready       bool
	Revision    string
}

// BuildChangeMarks constructs an immutable ChangeMarks lookup from a structured
// WorkerTreeChangeSet. Directories are never marked as changed files; only
// ancestor directories carry contains_changes.
func BuildChangeMarks(set workspace.WorkerTreeChangeSet) *ChangeMarks {
	files := make(map[RootPath]FileChangeMark, len(set.Files))
	dirs := make(map[RootPath]bool)
	for _, f := range set.Files {
		rel := path.Clean(strings.TrimPrefix(f.Path, "/"))
		if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		files[RootPath{RootID: f.RootID, Path: rel}] = FileChangeMark{
			Kind:        f.Kind,
			RenamedFrom: f.RenamedFrom,
		}
		for dir := path.Dir(rel); ; dir = path.Dir(dir) {
			dirs[RootPath{RootID: f.RootID, Path: dir}] = true
			if dir == "." {
				break
			}
		}
	}
	marks := &ChangeMarks{
		Files: files,
		Dirs:  dirs,
		Summary: ChangeSummary{
			Changed:         len(files),
			Deleted:         set.Deleted,
			UnmappedChanges: set.UnmappedChanges,
		},
		Ready: true,
	}
	marks.Revision = hashChangeMarks(marks)
	return marks
}

// UnavailableChangeMarks constructs a ChangeMarks snapshot reporting that the
// structured divergence producer failed or did not handle the tree kind (D11).
func UnavailableChangeMarks() *ChangeMarks {
	return &ChangeMarks{
		Unavailable: true,
		Ready:       true,
		Revision:    "unavailable",
	}
}

func hashChangeMarks(m *ChangeMarks) string {
	if m == nil {
		return ""
	}
	if m.Unavailable {
		return "unavailable"
	}
	keys := make([]RootPath, 0, len(m.Files))
	for k := range m.Files {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].RootID != keys[j].RootID {
			return keys[i].RootID < keys[j].RootID
		}
		return keys[i].Path < keys[j].Path
	})
	h := sha256.New()
	_, _ = h.Write([]byte("changed=" + strconv.Itoa(m.Summary.Changed) +
		";deleted=" + strconv.Itoa(m.Summary.Deleted) +
		";unmapped=" + strconv.Itoa(m.Summary.UnmappedChanges)))
	for _, k := range keys {
		f := m.Files[k]
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(k.RootID))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(k.Path))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(f.Kind))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(f.RenamedFrom))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ChangeProducer computes structured divergence for a leased worker branch.
type ChangeProducer func(ctx context.Context, branchRoot string, roots []projectroot.RootRef) (workspace.WorkerTreeChangeSet, error)

// ChangeCoalescer runs at most one divergence computation at a time for one
// disclosed worker workspace binding. Bursts of triggers arriving while a
// computation is in flight coalesce into at most one rerun (D11, V2).
type ChangeCoalescer struct {
	ctx      context.Context
	cancel   context.CancelFunc
	compute  func(ctx context.Context) (*ChangeMarks, error)
	onUpdate func(*ChangeMarks)

	mu      sync.Mutex
	running bool
	dirty   bool
	closed  bool
	current *ChangeMarks
	wg      sync.WaitGroup
}

// NewChangeCoalescer creates a per-binding coalescer bound to parentCtx.
func NewChangeCoalescer(
	parentCtx context.Context,
	compute func(ctx context.Context) (*ChangeMarks, error),
	onUpdate func(*ChangeMarks),
) *ChangeCoalescer {
	ctx, cancel := context.WithCancel(parentCtx)
	return &ChangeCoalescer{
		ctx:      ctx,
		cancel:   cancel,
		compute:  compute,
		onUpdate: onUpdate,
	}
}

// Trigger schedules a computation. If one is already running, it marks the
// coalescer dirty so exactly one rerun occurs after the current run finishes.
func (c *ChangeCoalescer) Trigger() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if c.running {
		c.dirty = true
		c.mu.Unlock()
		return
	}
	c.running = true
	c.dirty = false
	c.wg.Add(1)
	c.mu.Unlock()

	go c.run()
}

func (c *ChangeCoalescer) run() {
	defer c.wg.Done()
	for {
		if c.ctx.Err() != nil {
			c.mu.Lock()
			c.running = false
			c.dirty = false
			c.mu.Unlock()
			return
		}
		marks, err := c.compute(c.ctx)
		if c.ctx.Err() != nil {
			c.mu.Lock()
			c.running = false
			c.dirty = false
			c.mu.Unlock()
			return
		}
		if err != nil || marks == nil {
			marks = UnavailableChangeMarks()
		}
		c.mu.Lock()
		changed := c.current == nil || c.current.Revision != marks.Revision || c.current.Unavailable != marks.Unavailable
		c.current = marks
		again := c.dirty && !c.closed
		c.dirty = false
		if !again {
			c.running = false
		}
		c.mu.Unlock()

		if changed && c.onUpdate != nil {
			c.onUpdate(marks)
		}
		if !again {
			return
		}
	}
}

// Current returns the most recently published ChangeMarks, or nil if not yet computed.
func (c *ChangeCoalescer) Current() *ChangeMarks {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

// Close cancels any in-flight computation and waits for it to exit.
func (c *ChangeCoalescer) Close() {
	c.mu.Lock()
	c.closed = true
	c.dirty = false
	c.mu.Unlock()
	c.cancel()
	c.wg.Wait()
}
