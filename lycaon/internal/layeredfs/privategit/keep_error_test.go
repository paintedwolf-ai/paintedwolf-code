package privategit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWhatKeepsAWorkersObjectsFromTheStoreIsNamed(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(h *hostileRepo)
		ctx    func(t *testing.T) context.Context
		want   KeepCause
	}{
		"a ref that is a folder elsewhere": {change: func(h *hostileRepo) { h.link("refs/heads/linked", h.secret) }, want: CauseRepositoryUnreadable},
		"a ref to an object that is gone":  {change: func(h *hostileRepo) { h.write("refs/heads/gone", h.secretHead+"\n") }, want: CauseCheckFailed},
		"a store without room for its records": {change: func(h *hostileRepo) {
			leases := filepath.Join(h.mgr.store.RootDir(), "leases")
			testutil.FailErr(h.t, "move the records away", os.Rename(leases, leases+"-away"))
			testutil.FailErr(h.t, "put a file there", os.WriteFile(leases, nil, 0o600))
		}, want: CauseStoreFailed},
		"a pack that is none": {change: func(h *hostileRepo) {
			pack := "objects/pack/pack-" + strings.Repeat("a", 40)
			h.write(pack+".pack", strings.Repeat("not a pack ", 8))
			h.write(pack+".idx", strings.Repeat("not an index ", 8))
		}, want: CauseCheckFailed},
		"a misnamed loose object": {change: func(h *hostileRepo) {
			h.writeLoose(blobName("expected"), "different")
		}, want: CauseCheckFailed},
		"a symlinked worker object": {change: func(h *hostileRepo) {
			name := blobName("symlinked")
			h.link("objects/"+name[:2]+"/"+name[2:], h.secret)
		}, want: CauseRepositoryUnreadable},
		"a check that was stopped": {ctx: func(t *testing.T) context.Context {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			return ctx
		}},
		"no time left": {ctx: func(t *testing.T) context.Context {
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			t.Cleanup(cancel)
			return ctx
		}, want: CauseCheckTimedOut},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHostileRepo(t)
			h.run("read-tree", "HEAD")
			ctx := t.Context()
			if tc.change != nil {
				tc.change(h)
			}
			if tc.ctx != nil {
				ctx = tc.ctx(t)
			}
			view, err := getManagedView(h.mgr, h.viewID)
			testutil.FailErr(t, "find view", err)
			err = retainNewPrivateObjects(gitexec.AgentEntry(ctx), h.mgr, view, ".")
			if err == nil || causeOf(err) != tc.want {
				t.Fatalf("cause %q, want %q: %v", causeOf(err), tc.want, err)
			}
		})
	}
	if cause := causeOf(because(CauseStoreFailed, errors.Join(&TooManyEntriesError{Kind: EntriesRefs}))); cause != "" {
		t.Fatalf("a repository above a limit is given another cause: %q", cause)
	}
}

type stoppedSyncer struct{ err error }

func (s stoppedSyncer) SyncGitOverlayTo(string, string, string) error { return s.err }

// What the layer still holds of the repository is part of its objects, not a file of the work tree.
func TestARepositoryNotCarriedOverIsNotKept(t *testing.T) {
	h := newHostileRepo(t)
	_, finish, _, err := PrepareManagerViewOperation(gitexec.AgentEntry(t.Context()), h.mgr, h.trunk, "worker-"+h.viewID)
	testutil.FailErr(t, "prepare", err)
	view, err := getManagedView(h.mgr, h.viewID)
	testutil.FailErr(t, "find view", err)
	stopped := errors.New("no space left")
	view.syncer = stoppedSyncer{err: stopped}
	var kept *KeepError
	if err := finish(); !errors.As(err, &kept) || !errors.Is(kept.Objects, stopped) || kept.Files != nil || kept.Cause != "" || kept.Head != "" {
		t.Fatalf("a repository that was not carried over: %+v", kept)
	}
}

// A repository whose refs and index name what the store already keeps is not checked again.
func TestAnUnchangedRepositoryIsNotCheckedAgain(t *testing.T) {
	h := newHostileRepo(t)
	view, err := getManagedView(h.mgr, h.viewID)
	testutil.FailErr(t, "find view", err)
	lease := func() string {
		t.Helper()
		testutil.FailErr(t, "operation", h.operation(gitexec.AgentEntry(t.Context())))
		view.mu.Lock()
		defer view.mu.Unlock()
		return view.repos["."].leaseID
	}
	first := lease()
	if again := lease(); again != first {
		t.Fatalf("checked again without a change: %s after %s", again, first)
	}
	stagedFile := filepath.Join(t.TempDir(), "staged")
	testutil.FailErr(t, "write staged", os.WriteFile(stagedFile, []byte("staged\n"), 0o644))
	blob := h.run("hash-object", "-w", stagedFile)
	for name, change := range map[string]func(){
		"a commit":      func() { h.run("update-ref", "HEAD", h.commit("next", h.run("rev-parse", "HEAD"))) },
		"a new ref":     func() { h.run("update-ref", "refs/tags/tree", h.run("rev-parse", "HEAD^{tree}")) },
		"a staged file": func() { h.run("update-index", "--add", "--cacheinfo", "100644,"+blob+",staged") },
	} {
		before := lease()
		change()
		if after := lease(); after == before {
			t.Errorf("%s was not kept", name)
		}
	}
}
