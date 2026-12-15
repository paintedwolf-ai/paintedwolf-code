package navcapture

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
)

// A binding view exists only for one admitted capture build. The graph sees
// the original declaration file even though a subscriber excludes its calls.
// Missing warm syntax, stale pins and quota pressure leave ordinary name
// evidence available without performing another crawl or parse.
type bindingView struct {
	index                      *CaptureIndex
	scopeID, session, rootPath string
	gen                        uint64
	current                    func() bool
	charged                    int64
	cached                     bool
	timer                      *time.Timer
	used                       time.Time
	closeOnce                  sync.Once
	id                         graph.Identity
	files                      []graph.File
	inputs                     map[string]bindingInput
	source                     *graph.Source
	cache                      *graph.Cache
	parser                     *sourceparse.Parser
	inputBytes                 int64
	partial                    bool
}

type bindingContextKey struct{}

type bindingInput struct {
	file   graph.File
	data   []byte
	syntax graph.Syntax
}

func (b *snapshotBuild) bindingView(ctx context.Context) *bindingView {
	m := b.manifest
	if !b.bind || m.BindingCurrent == nil || m.Authorize == nil || !m.Enumerated || m.Visibility == "" || !m.BindingCurrent() || !m.Authorize(ctx) {
		return nil
	}
	v := &bindingView{
		index: b.index, scopeID: b.scopeID, session: m.BindingSession, rootPath: cleanAbs(m.RootPath), gen: b.invalidationGen, current: m.BindingCurrent, parser: sourceparse.New(), inputs: make(map[string]bindingInput),
		id: graph.Identity{RootID: m.RootID, Label: m.RootID, SnapshotID: strconv.FormatUint(m.Revision, 10), Visibility: m.Visibility},
	}
	v.cache = graph.NewCacheWithBudget(v)
	return v
}

func (v *bindingView) Validate(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !v.current() || v.index.ScopeInvalidationGen(v.scopeID) != v.gen {
		return graph.ErrRevoked
	}
	return nil
}

func (v *bindingView) Identity() graph.Identity { return v.id }
func (v *bindingView) Files(ctx context.Context) ([]graph.File, error) {
	if err := v.Validate(ctx); err != nil {
		return nil, err
	}
	if v.partial {
		return v.files, graph.ErrInventoryPartial
	}
	return v.files, nil
}

func (v *bindingView) Read(ctx context.Context, f graph.File) ([]byte, error) {
	in, ok := v.inputs[f.Path]
	if !ok || in.file != f {
		return nil, graph.ErrRevoked
	}
	return in.data, v.Validate(ctx)
}

func (v *bindingView) Version() string { return v.parser.Version() }
func (v *bindingView) Parse(ctx context.Context, f graph.File, _ []byte) (graph.Syntax, error) {
	in, ok := v.inputs[f.Path]
	if !ok || in.file != f {
		return graph.Syntax{}, graph.ErrRevoked
	}
	return in.syntax, v.Validate(ctx)
}

// Reserve borrows only unused navigation capacity. Optional binding evidence
// must never evict the warm rows or progress state of the underlying build.
func (v *bindingView) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	idx := v.index
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if root != v.id.RootID || n < 0 || n > idx.maxBytes-idx.activeBytes-idx.bytes {
		return nil, graph.ErrLimit
	}
	idx.activeBytes += n
	v.charged += n
	idx.peakBytes = max(idx.peakBytes, idx.activeBytes+idx.bytes)
	return func() {
		idx.mu.Lock()
		defer idx.mu.Unlock()
		v.charged -= n
		if v.cached {
			idx.bytes -= n
		} else {
			idx.activeBytes -= n
		}
	}, nil
}

// CaptureNavigation projects a single authorized miss under graph admission.
// A denied lease uses the ordinary facts path. After consuming the lease
// there must never be a second parse, including on unhealthy syntax.
func CaptureNavigation(ctx context.Context, path, lang string, src []byte) (repomap.FileTagOutcome, bool, error) {
	v, _ := ctx.Value(bindingContextKey{}).(*bindingView)
	if v == nil || v.Validate(ctx) != nil || v.inputBytes+int64(len(src)) > v.index.maxBytes/4 {
		return repomap.FileTagOutcome{}, false, nil
	}
	lease, release, err := v.cache.BeginProjection(ctx, v.id.RootID, int64(len(src)), v)
	if err != nil {
		return repomap.FileTagOutcome{}, false, nil
	}
	defer release()
	f := graph.File{Path: path, Lang: lang, Digest: fmt.Sprintf("%x", sha256.Sum256(src)), Size: int64(len(src))}
	syntax, facts, err := v.parser.ParseNavigation(lease, f, src)
	if err != nil {
		return repomap.FileTagOutcome{}, true, err
	}
	out := facts.FileTags(path, lang, src)
	if err := v.Validate(ctx); err != nil {
		return repomap.FileTagOutcome{}, true, err
	}
	v.store(ctx, f, src, syntax)
	return out, true, nil
}

func (v *bindingView) store(ctx context.Context, f graph.File, src []byte, syntax graph.Syntax) {
	n := int64(512+len(f.Path)+len(f.Lang)+cap(src)) + syntax.RetainedBytes()
	if n > v.index.maxBytes/4-v.inputBytes {
		return
	}
	if _, err := v.Reserve(ctx, v.id.RootID, n); err != nil {
		return
	}
	v.inputBytes += n
	v.files = append(v.files, f)
	v.inputs[f.Path] = bindingInput{file: f, data: src, syntax: syntax}
}

func (v *bindingView) close() {
	if v == nil {
		return
	}
	v.index.mu.Lock()
	cached := v.cached
	v.index.mu.Unlock()
	if !cached {
		v.dispose()
	}
}

func (v *bindingView) dispose() {
	v.closeOnce.Do(func() {
		if v == nil {
			return
		}
		if v.source != nil {
			_ = v.source.Close()
		}
		if v.cache != nil {
			_ = v.cache.Close()
		}
		v.dropInputs()
	})
}

func (v *bindingView) dropInputs() {
	v.inputs = nil
	v.files = nil
	v.index.mu.Lock()
	defer v.index.mu.Unlock()
	v.index.activeBytes -= v.inputBytes
	v.charged -= v.inputBytes
	v.inputBytes = 0
}

func (v *bindingView) prepare(ctx context.Context, eligible, excluded int, auth func(context.Context) bool) bool {
	if len(v.inputs) != eligible || eligible == 0 || v.Validate(ctx) != nil || !auth(ctx) {
		return false
	}
	v.partial = excluded != 0
	v.source = graph.NewSourceWithBudget(v.cache, v, v, v)
	if v.source.PrepareCalls(ctx) != nil || v.source.ValidateCalls(ctx, v.id) != nil || !auth(ctx) {
		return false
	}
	v.dropInputs()
	return true
}

// LookupCalls only reads an already prepared selection. The graph enforces
// per-target coverage, cancellation and the aggregate call-site limit.
func (p *ReachPreparation) PreparedCalls() *PreparedCalls {
	b := p.build
	b.mu.Lock()
	v := b.bindings
	b.mu.Unlock()
	return &PreparedCalls{view: v}
}

type PreparedCalls struct{ view *bindingView }

func (p *PreparedCalls) LookupCalls(ctx context.Context, target graph.CallTarget, limit int) graph.CallResult {
	if p == nil || p.view == nil {
		return graph.CallResult{Reason: "unprepared"}
	}
	v := p.view
	result, err := v.source.LookupCalls(ctx, v.id, target, limit)
	if err != nil || result.Scope != v.id {
		return graph.CallResult{Reason: "unavailable"}
	}
	return result
}

func (p *PreparedCalls) ValidateCalls(ctx context.Context) bool {
	return p == nil || p.view == nil || p.view.source.ValidateCalls(ctx, p.view.id) == nil
}
