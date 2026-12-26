package repochange

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
)

var publicationSeq atomic.Uint64

// Delivering reports whether a known change of root that may touch tree, root
// itself or a directory below it, has yet to reach every observer. A generation
// counts from the moment its change is accepted, so EpochCurrent alone does not
// say that observers know about it.
func Delivering(root, tree string) bool { return Delivery(root, tree) != nil }

// DeliveringByKey reports Delivering for pre-resolved physical directory keys
// without touching the filesystem.
func DeliveringByKey(rootKey, treeKey PhysicalKey) bool {
	return DeliveryByKey(rootKey, treeKey) != nil
}

// Delivery returns the end of one change that Delivering counts, or nil.
func Delivery(root, tree string) <-chan struct{} {
	return DeliveryByKey(PhysicalKey(physicalDir(root)), PhysicalKey(physicalDir(tree)))
}

// DeliveryByKey returns Delivery for pre-resolved physical directory keys
// without touching the filesystem.
func DeliveryByKey(rootKey, treeKey PhysicalKey) <-chan struct{} {
	rel, ok := relWithinRoot(string(rootKey), string(treeKey))
	if !ok {
		rel = "."
	}
	return processWatchers().debounce.delivery(string(rootKey), rel)
}

func logPublicationEvent(ctx context.Context, ev Event, pubSeq uint64, started time.Time) {
	scopeCount, maxDepth, rootIncluded, hasResync := summarizeEventScopes(ev)
	slog.DebugContext(ctx, "repochange publication",
		"phase", "repochange_publish",
		"state", string(observability.PhaseStateCompleted),
		"result", string(observability.PhaseResultOK),
		"pub_seq", pubSeq,
		"root_hash", observability.OpaqueRootHash(ev.ProjectDir),
		"kind", eventKindName(ev.Kind),
		"sources", ev.Sources(),
		"producer_cause", string(ev.ProducerCause),
		"debounce_collapsed", ev.DebounceCollapsed,
		"epoch_boot_id", ev.EpochBootID,
		"first_epoch", ev.FirstWorktreeEpoch,
		"epoch", ev.WorktreeEpoch,
		"opening_epoch", ev.Opening.Epoch.Value,
		"opening_incarnation", ev.Opening.Incarnation,
		"scope_count", scopeCount,
		"scope_max_depth", maxDepth,
		"root_included", rootIncluded,
		"has_resync", hasResync,
		"duration_ms", max(int64(0), time.Since(started).Milliseconds()),
	)
}

func eventKindName(kind Kind) string {
	switch kind {
	case HeadMoved:
		return "head_moved"
	case WorktreeChanged:
		return "worktree_changed"
	case IndexChanged:
		return "index_changed"
	default:
		return "unknown"
	}
}

func summarizeEventScopes(ev Event) (count, maxDepth int, rootIncluded, hasResync bool) {
	if len(ev.Changes) > 0 {
		count = len(ev.Changes)
		for _, ch := range ev.Changes {
			if ch.Kind == WorktreeChangeResync {
				hasResync = true
			}
			d, isRoot := pathScopeDepth(ch.Path)
			if isRoot {
				rootIncluded = true
			}
			if d > maxDepth {
				maxDepth = d
			}
		}
		return count, maxDepth, rootIncluded, hasResync
	}
	count = len(ev.Paths)
	for _, p := range ev.Paths {
		d, isRoot := pathScopeDepth(p)
		if isRoot {
			rootIncluded = true
		}
		if d > maxDepth {
			maxDepth = d
		}
	}
	return count, maxDepth, rootIncluded, hasResync
}

func pathScopeDepth(path string) (depth int, isRoot bool) {
	if path == "" || path == "." {
		return 0, true
	}
	depth = 1
	for i := 0; i < len(path); i++ {
		if path[i] == '/' {
			depth++
		}
	}
	return depth, false
}
