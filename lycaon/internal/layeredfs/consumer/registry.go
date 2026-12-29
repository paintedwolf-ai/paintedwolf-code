package consumer

import (
	"context"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

var branchEngineRegistry sync.Map // map[string]*Engine

// RegisterBranchEngine associates a worker branch root or mount directory with its consumer Engine.
func RegisterBranchEngine(branchRoot string, eng *Engine) {
	cleaned := filepath.Clean(branchRoot)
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
	cleaned := filepath.Clean(branchRoot)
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
	targetAbs := filepath.Clean(branchRoot)
	cleanRel, err := layeredfs.SanitizeRelPath(rel)
	if err != nil {
		return nil, "", "", false
	}
	if cleanRel != "." {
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

// DivergenceChanges preserves the journal's rename source when it is known.
func (e *Engine) DivergenceChanges(ctx context.Context) ([]layeredfs.PathChange, error) {
	sum, err := e.ComputeDivergence(ctx, "")
	if err != nil {
		return nil, err
	}
	changes := make([]layeredfs.PathChange, 0, len(sum.Entries))
	for _, d := range sum.Entries {
		changes = append(changes, layeredfs.PathChange{
			Path: d.Path, PreviousPath: d.PreviousPath, Kind: d.EntryKind, Deleted: d.Kind == DivergenceDeleted, Added: d.Kind == DivergenceAdded,
		})
	}
	return changes, nil
}
