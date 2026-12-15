package repochange

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
)

var (
	credObsMu       sync.RWMutex
	credObservers   map[uint64]Observer
	credObserverSeq uint64

	credEpochMu    sync.Mutex
	credEpochByDir = map[string]uint64{}
	credPublishing = map[publicationKey]chan struct{}{}
)

// RegisterCredentialObserver subscribes to consumer-only credential events
// routed from catalog boundary paths without invalidating source caches.
func RegisterCredentialObserver(obs Observer) func() {
	if obs == nil {
		return func() {}
	}
	credObsMu.Lock()
	if credObservers == nil {
		credObservers = make(map[uint64]Observer)
	}
	credObserverSeq++
	id := credObserverSeq
	credObservers[id] = obs
	credObsMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			credObsMu.Lock()
			delete(credObservers, id)
			credObsMu.Unlock()
		})
	}
}

// NotifyCredential publishes a credential-only event on the credential epoch
// sequence without advancing the shared source worktree epoch.
func NotifyCredential(ctx context.Context, ev Event) {
	if ev.ProjectDir == "" || ev.Kind == 0 {
		return
	}
	dir := canonicalDir(ev.ProjectDir)
	if dir == "" {
		return
	}
	ev.ProjectDir = dir
	if ev.Kind == WorktreeChanged {
		ev.Changes = normalizeWorktreeChanges(dir, ev.Paths, ev.Changes)
		ev.Paths = pathsFromChanges(ev.Changes)
	}
	if ev.Kind == WorktreeChanged && ev.Source == SourceWatcher && len(ev.Changes) > 0 {
		changes := ev.Changes[:0]
		for _, change := range ev.Changes {
			if !IsPrivatePath(filepath.Join(dir, change.Path)) {
				changes = append(changes, change)
			}
		}
		if len(changes) == 0 {
			return
		}
		ev.Changes = changes
		ev.Paths = pathsFromChanges(changes)
	}
	if ev.WorktreeEpoch == 0 || ev.EpochBootID == "" {
		root := physicalDir(dir)
		done := make(chan struct{})
		epoch := beginCredentialPublication(root, done)
		defer finishCredentialPublication(root, epoch, done)
		ev.FirstWorktreeEpoch = epoch.Value
		ev.WorktreeEpoch = epoch.Value
		ev.EpochBootID = epoch.BootID
	} else if ev.FirstWorktreeEpoch == 0 {
		ev.FirstWorktreeEpoch = ev.WorktreeEpoch
	}
	credObsMu.RLock()
	ids := make([]uint64, 0, len(credObservers))
	for id := range credObservers {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	snapshot := make([]Observer, 0, len(ids))
	for _, id := range ids {
		snapshot = append(snapshot, credObservers[id])
	}
	credObsMu.RUnlock()
	for _, fn := range snapshot {
		fn(ctx, ev)
	}
}

// CurrentCredentialEpoch returns the current credential-only generation,
// initializing a clean root at one.
func CurrentCredentialEpoch(root string) Epoch {
	return CurrentCredentialEpochByKey(physicalDir(root))
}

// CurrentCredentialEpochByKey returns the current credential-only generation
// for a pre-resolved physical key without performing filesystem I/O.
func CurrentCredentialEpochByKey(key string) Epoch {
	credEpochMu.Lock()
	defer credEpochMu.Unlock()
	if credEpochByDir[key] == 0 {
		credEpochByDir[key] = 1
	}
	return Epoch{BootID: epochBoot, Value: credEpochByDir[key]}
}

// CredentialEpochCurrent reports whether root still has the supplied
// credential-only generation.
func CredentialEpochCurrent(root string, epoch Epoch) bool {
	return CurrentCredentialEpoch(root) == epoch
}

// CredentialEpochCurrentByKey reports whether a pre-resolved physical key still
// has the supplied credential-only generation without performing filesystem I/O.
func CredentialEpochCurrentByKey(key string, epoch Epoch) bool {
	return key != "" && CurrentCredentialEpochByKey(key) == epoch
}

// AdvanceCredentialEpoch marks root dirty on the credential-only stream
// immediately and returns its new generation.
func AdvanceCredentialEpoch(root string) Epoch {
	root = physicalDir(root)
	credEpochMu.Lock()
	defer credEpochMu.Unlock()
	return advanceCredential(root)
}

func advanceCredential(root string) Epoch {
	credEpochByDir[root]++
	return Epoch{BootID: epochBoot, Value: credEpochByDir[root]}
}

// CredentialPublicationAfter returns the completion channel for a
// credential-only event publishing the generation immediately after prior.
func CredentialPublicationAfter(root string, prior Epoch) <-chan struct{} {
	return CredentialPublicationAfterByKey(physicalDir(root), prior)
}

// CredentialPublicationAfterByKey is the pre-resolved-key variant of
// CredentialPublicationAfter that performs no filesystem canonicalization.
func CredentialPublicationAfterByKey(key string, prior Epoch) <-chan struct{} {
	if key == "" || prior.BootID != epochBoot {
		return nil
	}
	credEpochMu.Lock()
	defer credEpochMu.Unlock()
	return credPublishing[publicationKey{root: key, generation: prior.Value + 1}]
}

func beginCredentialPublication(root string, done chan struct{}) Epoch {
	credEpochMu.Lock()
	defer credEpochMu.Unlock()
	epoch := advanceCredential(root)
	credPublishing[publicationKey{root: root, generation: epoch.Value}] = done
	return epoch
}

func finishCredentialPublication(root string, epoch Epoch, done chan struct{}) {
	credEpochMu.Lock()
	defer credEpochMu.Unlock()
	delete(credPublishing, publicationKey{root: root, generation: epoch.Value})
	close(done)
}
