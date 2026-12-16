package navcapture

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
)

// A binding view exists only for one admitted capture build. The graph sees
// the original declaration file even though a subscriber excludes its calls.
// Missing warm syntax, stale pins and quota pressure leave ordinary name
// evidence available without performing another crawl or parse.
type bindingView struct {
	index      *CaptureIndex
	scopeID    string
	gen        uint64
	current    func() bool
	version    string
	id         graph.Identity
	files      []graph.File
	inputs     map[string]bindingInput
	source     *graph.Source
	cache      *graph.Cache
	parser     *sourceparse.Parser
	inputBytes int64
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
	// The previous build can finish and shed its final subscriber
	// between foreground selection and this subscriber's settlement.
	// Replay ordinary rows under the current pins, but do not reread
	// those files to replace an already valid detached graph.
	req := ReachRequest{Manifest: m, Language: b.family, BindCalls: true}
	if ready := b.index.PreparedCalls(ctx, req); ready != nil && ready.ValidateCalls(ctx) {
		return nil
	}
	v := &bindingView{
		index: b.index, scopeID: b.scopeID, gen: b.invalidationGen, current: m.BindingCurrent, parser: sourceparse.New(), inputs: make(map[string]bindingInput),
		id: graph.Identity{RootID: m.RootID, Label: m.RootID, SnapshotID: strconv.FormatUint(m.Revision, 10), Visibility: m.Visibility},
	}
	v.version = v.parser.Version()
	v.cache = graph.NewCacheWithBudget(v)
	return v
}

func (v *bindingView) Validate(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.parser.Version() != v.version || !v.current() || v.index.ScopeInvalidationGen(v.scopeID) != v.gen {
		return graph.ErrRevoked
	}
	return nil
}

func (v *bindingView) Identity() graph.Identity { return v.id }
func (v *bindingView) Files(ctx context.Context) ([]graph.File, error) {
	if err := v.Validate(ctx); err != nil {
		return nil, err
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
	idx.peakBytes = max(idx.peakBytes, idx.activeBytes+idx.bytes)
	return func() { idx.releaseActiveBytes(n) }, nil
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
	out := facts.FileTags(path, lang)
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
	if v.source != nil {
		_ = v.source.Close()
	}
	_ = v.cache.Close()
	v.index.releaseActiveBytes(v.inputBytes)
}

// Detach only the bounded call index. The source, cache, replay inputs and
// authorization functions never escape the admitted background operation.
func (v *bindingView) prepare(ctx context.Context, b *snapshotBuild, eligible, excluded int) {
	if len(v.inputs) != eligible || eligible == 0 || v.Validate(ctx) != nil || !b.manifest.Authorize(ctx) {
		return
	}
	v.source = graph.NewSourceWithBudget(v.cache, v, v, v)
	if v.source.PrepareCalls(ctx) != nil || v.source.ValidateCalls(ctx, v.id) != nil || !b.manifest.Authorize(ctx) {
		return
	}
	calls, err := v.source.DetachCalls(ctx, v.id, callBudget{v.index, v.id.RootID})
	if err != nil {
		return
	}
	m := b.manifest
	ready := &callSnapshot{mixed: excluded != 0, calls: calls, id: v.id, scopeID: v.scopeID, session: m.BindingSession, rootPath: cleanAbs(m.RootPath), gen: v.gen, version: v.version}
	if v.Validate(ctx) != nil || !m.Authorize(ctx) || !v.index.keepPrepared(b, ready) {
		_ = calls.Close()
	}
}
