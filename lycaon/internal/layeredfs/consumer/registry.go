package consumer

import (
	"context"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

var branchEngineRegistry sync.Map // map[string]*Engine

// RegisterBranchEngine associates a worker branch root or mount directory with its consumer Engine.
func RegisterBranchEngine(branchRoot string, eng *Engine) {
	cleaned := filepath.Clean(strings.TrimSpace(branchRoot))
	if cleaned == "" || cleaned == "." || eng == nil {
		return
	}
	branchEngineRegistry.Store(cleaned, eng)
}

// UnregisterEngine removes every association of eng, so nothing can reach a settled view.
func UnregisterEngine(eng *Engine) {
	if eng == nil {
		return
	}
	branchEngineRegistry.Range(func(k, v any) bool {
		if v == eng {
			branchEngineRegistry.CompareAndDelete(k, eng)
		}
		return true
	})
}

// RestoreEngine re-registers eng for its view's paths and branchRoot after a settlement failed, so a
// view that is still live stays reachable.
func RestoreEngine(eng *Engine, branchRoot string) {
	if eng == nil {
		return
	}
	eng.registerViewPaths()
	RegisterBranchEngine(branchRoot, eng)
}

// LookupBranchEngine finds the registered consumer Engine for branchRoot or a path below it.
func LookupBranchEngine(branchRoot string) (*Engine, bool) {
	cleaned := filepath.Clean(strings.TrimSpace(branchRoot))
	if cleaned == "" || cleaned == "." {
		return nil, false
	}
	if v, ok := branchEngineRegistry.Load(cleaned); ok {
		return v.(*Engine), true
	}
	var matched *Engine
	branchEngineRegistry.Range(func(k, v any) bool {
		if hasPathPrefix(cleaned, k.(string)) {
			matched = v.(*Engine)
			return false
		}
		return true
	})
	return matched, matched != nil
}

// ResolveBranchEnginePath maps a branchRoot and relative path to a registered (Engine, rootID, rootRel).
func ResolveBranchEnginePath(branchRoot, rel string) (*Engine, string, string, bool) {
	eng, ok := LookupBranchEngine(branchRoot)
	if !ok || eng == nil {
		return nil, "", "", false
	}
	targetAbs := filepath.Clean(strings.TrimSpace(branchRoot))
	cleanRel := strings.Trim(filepath.ToSlash(strings.TrimSpace(rel)), "/")
	if cleanRel != "" && cleanRel != "." {
		targetAbs = filepath.Join(targetAbs, filepath.FromSlash(cleanRel))
	}
	for _, rootID := range eng.rootOrder {
		mnt, hasMnt := eng.mountedPaths[rootID]
		if hasMnt && hasPathPrefix(targetAbs, mnt) {
			sub, err := filepath.Rel(mnt, targetAbs)
			if err == nil {
				sub = filepath.ToSlash(sub)
				if sub == "" {
					sub = "."
				}
				return eng, rootID, sub, true
			}
		}
	}
	rootID := eng.PrimaryRootID()
	if rootID == "" {
		return nil, "", "", false
	}
	if cleanRel == "" {
		cleanRel = "."
	}
	if len(eng.rootOrder) > 1 && cleanRel != "." {
		parts := strings.SplitN(cleanRel, "/", 2)
		if _, exists := eng.rootsByID[parts[0]]; exists {
			if len(parts) == 1 {
				return eng, parts[0], ".", true
			}
			return eng, parts[0], parts[1], true
		}
	}
	return eng, rootID, cleanRel, true
}

// HasIndex reports whether a SourceIndexProvider is attached to the Engine.
func (e *Engine) HasIndex() bool { return e != nil && e.index != nil }

// PrimaryRootID returns the primary root ID (or first root ID) configured on the Engine.
func (e *Engine) PrimaryRootID() string {
	for _, id := range e.rootOrder {
		if e.rootsByID[id].IsPrimary {
			return id
		}
	}
	if len(e.rootOrder) > 0 {
		return e.rootOrder[0]
	}
	return ""
}

// MountedRootSpecs returns the Engine's roots with TrunkPath set to each root's mounted workspace path.
func (e *Engine) MountedRootSpecs() []layeredfs.RootSpec {
	out := make([]layeredfs.RootSpec, 0, len(e.rootOrder))
	for _, id := range e.rootOrder {
		spec := e.rootsByID[id]
		if mnt, ok := e.mountedPaths[id]; ok && mnt != "" {
			spec.TrunkPath = mnt
		}
		out = append(out, spec)
	}
	return out
}

// DivergenceRelativePaths returns sorted relative (or root-prefixed when multi-root) divergence
// paths for promotion preview and completion checks in O(changed) time.
// RelativeDivergenceEntry describes one diverged entry in a branch engine.
type RelativeDivergenceEntry struct {
	Path    string
	Kind    layeredfs.EntryKind
	Deleted bool
}

// DivergenceRelativeEntries returns the diverged entries of the branch engine,
// preserving entry kind and deletion state.
func (e *Engine) DivergenceRelativeEntries(ctx context.Context, checkpointID string) ([]RelativeDivergenceEntry, error) {
	sum, err := e.ComputeDivergence(ctx, checkpointID)
	if err != nil {
		return nil, err
	}
	multiRoot := len(e.rootOrder) > 1
	seen := make(map[string]int, len(sum.Entries)*2)
	out := make([]RelativeDivergenceEntry, 0, len(sum.Entries))
	addQP := func(qp layeredfs.QualifiedPath, kind layeredfs.EntryKind, deleted bool) {
		if qp.Rel == "" || qp.Rel == "." || IsInternalStoragePath(qp.Rel) {
			return
		}
		p := qp.Rel
		if multiRoot && qp.RootID != "" {
			p = qp.RootID + "/" + qp.Rel
		}
		if idx, exists := seen[p]; !exists {
			seen[p] = len(out)
			out = append(out, RelativeDivergenceEntry{Path: p, Kind: kind, Deleted: deleted})
		} else if !deleted && out[idx].Deleted {
			out[idx] = RelativeDivergenceEntry{Path: p, Kind: kind, Deleted: false}
		}
	}
	for _, d := range sum.Entries {
		if d.PreviousPath != nil {
			addQP(*d.PreviousPath, d.EntryKind, true)
		}
		addQP(d.Path, d.EntryKind, d.Kind == DivergenceDeleted)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// DivergenceRelativePaths returns sorted relative paths of diverged entries.
func (e *Engine) DivergenceRelativePaths(ctx context.Context, checkpointID string) ([]string, error) {
	entries, err := e.DivergenceRelativeEntries(ctx, checkpointID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.Path)
	}
	return out, nil
}
