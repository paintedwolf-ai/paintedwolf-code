package repochange

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
)

type publicationKey struct {
	root       string
	generation uint64
}

var publicationSeq atomic.Uint64

// PublicationAfter returns the completion channel for an event publishing
// the generation immediately after prior. A dirty epoch with no publication
// still requires reconciliation.
func PublicationAfter(root string, prior Epoch) <-chan struct{} {
	return PublicationAfterByKey(physicalDir(root), prior)
}

// PublicationAfterByKey is the pre-resolved-key variant of PublicationAfter
// that performs no filesystem canonicalization under caller locks.
func PublicationAfterByKey(key string, prior Epoch) <-chan struct{} {
	if key == "" || prior.BootID != epochBoot {
		return nil
	}
	epochMu.Lock()
	defer epochMu.Unlock()
	return publishing[publicationKey{root: key, generation: prior.Value + 1}]
}

func beginPublication(root string, done chan struct{}) Epoch {
	epochMu.Lock()
	defer epochMu.Unlock()
	epoch := advance(root)
	publishing[publicationKey{root: root, generation: epoch.Value}] = done
	return epoch
}

func finishPublication(root string, epoch Epoch, done chan struct{}) {
	epochMu.Lock()
	defer epochMu.Unlock()
	delete(publishing, publicationKey{root: root, generation: epoch.Value})
	close(done)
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
		"source", string(ev.Source),
		"producer_cause", string(ev.ProducerCause),
		"debounce_collapsed", ev.DebounceCollapsed,
		"epoch_boot_id", ev.EpochBootID,
		"first_epoch", ev.FirstWorktreeEpoch,
		"epoch", ev.WorktreeEpoch,
		"opening_epoch", ev.OpenedEpoch,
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
