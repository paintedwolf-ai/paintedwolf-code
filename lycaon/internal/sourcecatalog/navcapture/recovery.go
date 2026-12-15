package navcapture

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

// One optional, immutable syntax projection lives with the ordinary LRU
// entry. Its verified bytes are reread only for a background graph rebuild.
type cachedSyntax struct {
	file                         graph.File
	syntax                       graph.Syntax
	session, visibility, version string
	bytes                        int64
}

func (v *bindingView) completeInput(ctx context.Context, b *snapshotBuild, key captureCacheKey, lang string, read func(context.Context) ([]byte, error), miss bool) {
	idx := v.index
	if v.Validate(ctx) != nil {
		return
	}
	if _, ok := v.inputs[key.relPath]; !ok && !miss {
		// A warm FileCapture can predate graph support or belong to a previous
		// revision. Recover from exact current pins, never from spelling alone.
		data, err := read(ctx)
		if err != nil || v.Validate(ctx) != nil {
			return
		}
		idx.mu.Lock()
		var hit *cachedSyntax
		if e := idx.entries[key]; e != nil {
			hit = e.Value.(*captureCacheEntry).rich
		}
		idx.mu.Unlock()
		if hit != nil && hit.session == b.manifest.BindingSession && hit.visibility == v.id.Visibility && hit.version == v.version && hit.file.Lang == lang && hit.file.Digest == fmt.Sprintf("%x", sha256.Sum256(data)) {
			v.store(ctx, hit.file, data, hit.syntax)
			return
		}
		if _, used, _ := CaptureNavigation(ctx, key.relPath, lang, data); used {
			idx.parses.Add(1)
		}
	}
	in, ok := v.inputs[key.relPath]
	if !ok || v.Validate(ctx) != nil {
		return
	}
	size := int64(512+len(key.relPath)+len(v.id.Visibility)+len(v.version)) + in.syntax.RetainedBytes()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	e := idx.entries[key]
	if e == nil || idx.builds[b.key] != b || idx.scopeInvalidationGens[b.scopeID] != b.invalidationGen || ctx.Err() != nil {
		return
	}
	ent := e.Value.(*captureCacheEntry)
	if ent.rich != nil || size > idx.maxBytes/4-ent.bytes || size > idx.maxBytes-idx.activeBytes-idx.bytes {
		return
	}
	ent.rich = &cachedSyntax{file: in.file, syntax: in.syntax, session: b.manifest.BindingSession, visibility: v.id.Visibility, version: v.version, bytes: size}
	ent.bytes += size
	idx.bytes += size
	idx.peakBytes = max(idx.peakBytes, idx.bytes+idx.activeBytes)
}

// Recovery can be requested only once per delivered occurrence. A bounded
// cooldown prevents repeated warm misses under quota or unsupported syntax.
type recoveryAttempt struct {
	session string
	until   time.Time
}

func (idx *CaptureIndex) MayRecover(req ReachRequest) bool {
	if !req.BindCalls || !req.Manifest.Enumerated {
		return false
	}
	key := snapshotBuildKey(req.Manifest, filekind.LanguageFamily(req.Language))
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return idx.builds[key] != nil || !time.Now().Before(idx.attempts[key].until)
}

func (idx *CaptureIndex) recordFailure(b *snapshotBuild) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.builds[b.key] != b || idx.prepared[b.key] != nil {
		return
	}
	if idx.attempts == nil {
		idx.attempts = map[string]recoveryAttempt{}
	}
	if len(idx.attempts) >= 16 {
		var oldest string
		for k, a := range idx.attempts {
			if oldest == "" || a.until.Before(idx.attempts[oldest].until) {
				oldest = k
			}
		}
		delete(idx.attempts, oldest)
	}
	idx.attempts[b.key] = recoveryAttempt{b.manifest.BindingSession, time.Now().Add(time.Minute)}
}
