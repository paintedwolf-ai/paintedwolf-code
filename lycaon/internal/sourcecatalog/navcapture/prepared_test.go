package navcapture

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPreparedCallsRevalidateAndReleaseWithoutReparsing(t *testing.T) {
	const decl = "def helper(): return 1\n"
	const use = "from a import helper as h\ndef run(): return h()\n"
	for _, mode := range []string{"clear", "root", "scope", "budget", "mixed", "incomplete", "unreadable", "unpinned"} {
		t.Run(mode, func(t *testing.T) {
			idx := NewCaptureIndex(nil, nil, 0, 0)
			root := t.TempDir()
			var stale, revoked, attempted, repaired atomic.Bool
			m := CaptureManifest{RootPath: root, RootID: "r", ViewID: "v", ScopeID: "p", BindingSession: "s", Visibility: "p:s:v", Revision: 4, Enumerated: true,
				Authorize: func(context.Context) bool { return !revoked.Load() }, BindingCurrent: func() bool { return !stale.Load() },
				Files: []PinnedFile{{RootID: "r", RootPath: root, Path: "a.py", OverlayBytes: []byte(decl)}, {RootID: "r", RootPath: root, Path: "use.py", OverlayBytes: []byte(use)}}}
			if mode == "mixed" || mode == "incomplete" || mode == "unreadable" || mode == "unpinned" {
				m.Files = append(m.Files, PinnedFile{RootID: "r", RootPath: root, Path: "other.go", OverlayBytes: []byte("package other")}, PinnedFile{RootID: "r", RootPath: root, Path: "README.md", OverlayBytes: []byte("# doc")})
				m.Enumerated = mode != "incomplete"
				if mode == "unreadable" || mode == "unpinned" {
					m.Files = append(m.Files, PinnedFile{RootID: "r", RootPath: root, Path: "maybe.py", ContentDigest: fmt.Sprintf("%x", sha256.Sum256([]byte("pass\n"))), ReadBytes: func(context.Context) ([]byte, error) {
						attempted.Store(true)
						if !repaired.Load() {
							return nil, graph.ErrRevoked
						}
						return []byte("pass\n"), nil
					}})
					if mode == "unpinned" {
						m.Files[len(m.Files)-1].ContentDigest = ""
					}
				}
			}
			target := graph.CallTarget{Path: "a.py", Language: "python", Name: "helper", Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(decl)))}
			req := ReachRequest{Manifest: m, BindCalls: true, Language: "python", TargetNames: []string{"helper"}, Analyzer: func(ctx context.Context, path string, src []byte) (FileCapture, error) {
				out, used, err := CaptureNavigation(ctx, path, "python", src)
				if !used || err != nil {
					return FileCapture{}, fmt.Errorf("capture %s used=%v err=%v", path, used, err)
				}
				if path == target.Path {
					for _, d := range out.Definitions {
						if d.Name == target.Name {
							target.StartByte, target.EndByte = d.StartByte, d.EndByte
						}
					}
				}
				return FileCapture{Language: out.Language}, nil
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			t.Cleanup(func() { idx.ClearBindings("s") })
			if mode == "budget" {
				release, err := (callBudget{idx, "r"}).Reserve(ctx, "r", idx.maxBytes/4)
				testutil.FailErr(t, "fill retained quota", err)
				defer release()
			}
			sub := idx.StartPreparation(ctx, req)
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-sub.Done():
			}
			completed := sub.Snapshot()
			sub.Unsubscribe()
			if mode == "unreadable" || mode == "unpinned" {
				missing := idx.PreparedCalls(ctx, req)
				if r := missing.LookupCalls(ctx, target, 2); attempted.Load() != (mode == "unreadable") || completed.Coverage.Complete || missing != nil || r.Complete || len(r.Resolved) != 0 {
					t.Fatalf("unreadable same-family pin yielded aliases: %+v %+v", completed, r)
				}
				req.Manifest.Revision++
				if mode == "unpinned" {
					req.Manifest.Files[len(req.Manifest.Files)-1].OverlayBytes = []byte("pass\n")
				} else {
					repaired.Store(true)
				}
				retry := idx.StartPreparation(ctx, req)
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-retry.Done():
				}
				retry.Unsubscribe()
				if r := idx.PreparedCalls(ctx, req).LookupCalls(ctx, target, 2); r.Complete || r.Reason != "partial_analysis" || len(r.Resolved) != 1 || r.Resolved[0].Path != "use.py" {
					t.Fatalf("failed to recover after pin repair: %+v", r)
				}
				return
			}
			if mode == "incomplete" {
				if completed.Coverage.Complete || idx.PreparedCalls(ctx, req) != nil {
					t.Fatal("incomplete manifest published bindings")
				}
				return
			}
			before := idx.Stats()
			if before.ActiveBuildBytes != 0 || before.Parses != 2 || !completed.Coverage.Complete {
				t.Fatalf("incomplete build %+v %+v", before, completed)
			}
			got := idx.PreparedCalls(ctx, req)
			if mode == "budget" {
				if r := got.LookupCalls(ctx, target, 2); got != nil || r.Complete || r.Reason != "unprepared" {
					t.Fatalf("unexpected retained projection %+v", r)
				}
				return
			}
			if got == nil {
				t.Fatal("no prepared calls")
			}
			for range 2 {
				r := got.LookupCalls(ctx, target, 2)
				if r.Complete != (mode != "mixed") || mode == "mixed" && r.Reason != "partial_analysis" || len(r.Resolved) != 1 || r.Resolved[0].Path != "use.py" {
					t.Fatalf("wrong alias %+v", r)
				}
			}
			for _, flag := range []*atomic.Bool{&stale, &revoked} {
				flag.Store(true)
				if r := got.LookupCalls(ctx, target, 2); got.ValidateCalls(ctx) || r.Complete || len(r.Resolved) != 0 {
					t.Fatalf("stale evidence %+v", r)
				}
				flag.Store(false)
			}
			other := req
			other.Manifest.Revision++
			if idx.PreparedCalls(ctx, other) != nil {
				t.Fatal("incompatible snapshot")
			}
			other = req
			other.Manifest.BindingSession = "another"
			if idx.PreparedCalls(ctx, other) != nil {
				t.Fatal("wrong session")
			}
			done := make(chan graph.CallResult, 1)
			held, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			var once sync.Once
			req.Manifest.Authorize = func(ctx context.Context) bool {
				once.Do(func() { close(held) })
				select {
				case <-ctx.Done():
					return false
				case <-resume:
					return true
				}
			}
			go func() { done <- idx.PreparedCalls(ctx, req).LookupCalls(ctx, target, 2) }()
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-held:
			}
			switch mode {
			case "clear", "mixed":
				idx.ClearBindings("s")
			case "root":
				idx.InvalidateRoot(root)
			case "scope":
				idx.InvalidateScope("p")
			}
			release()
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case r := <-done:
				if r.Complete || len(r.Resolved) != 0 {
					t.Fatalf("revoked in-flight %+v", r)
				}
			}
			after := idx.Stats()
			if got.ValidateCalls(ctx) || idx.PreparedCalls(ctx, req) != nil || after.Bytes >= before.Bytes || after.Parses != before.Parses || after.ActiveBuildBytes != 0 || idx.preparedBytes != 0 {
				t.Fatalf("stale result or leaked account before=%+v after=%+v", before, after)
			}
		})
	}
}

func TestPreparedCallsRecoverWarmAliasesAndChangedPins(t *testing.T) {
	const decl = "def helper(): return 1\n"
	const use = "from a import helper as h\ndef run(): return h()\n"
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	idx := NewCaptureIndex(nil, nil, 0, 0)
	defer idx.ClearBindings("s")
	m := CaptureManifest{RootPath: root, RootID: "r", ScopeID: "p", ViewID: "v", Visibility: "p:s:v", BindingSession: "s", Revision: 1, Enumerated: true,
		BindingCurrent: func() bool { return true }, Authorize: func(context.Context) bool { return true },
		Files: []PinnedFile{{RootID: "r", RootPath: root, Path: "a.py", OverlayBytes: []byte(decl)}, {RootID: "r", RootPath: root, Path: "use.py", OverlayBytes: []byte(use)}}}
	req := ReachRequest{Manifest: m, Language: "python", TargetNames: []string{"helper"}, BindCalls: true, Analyzer: func(ctx context.Context, path string, src []byte) (FileCapture, error) {
		out, used, err := CaptureNavigation(ctx, path, "python", src)
		if err != nil || !used {
			return FileCapture{}, fmt.Errorf("graph projection missing path=%s err=%v", path, err)
		}
		return FileCapture{Language: out.Language}, nil
	}}
	// Simulate a selection that previously requested only ordinary facts for
	// the caller. Its first binding must admit exactly one richer projection.
	warm := req
	warm.Manifest.Files = m.Files[1:]
	warm.BindCalls = false
	warm.Analyzer = func(context.Context, string, []byte) (FileCapture, error) {
		return FileCapture{Language: "python"}, nil
	}
	if r := idx.LookupReach(ctx, warm); !r.Coverage.Complete || idx.Stats().Parses != 1 {
		t.Fatalf("ordinary capture %+v", r)
	}
	target := graph.CallTarget{Path: "a.py", Language: "python", Name: "helper", Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(decl))), EndByte: len(decl) - 1}
	build := func(parses int64) {
		t.Helper()
		p := idx.StartPreparation(ctx, req)
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-p.Done():
		}
		p.Unsubscribe()
		if st := idx.Stats(); st.Parses != parses || st.ActiveBuildBytes != 0 || st.PeakBytes > idx.maxBytes {
			t.Fatalf("graph work %+v want %d parses", st, parses)
		}
	}
	lookup := func(line int) *PreparedCalls {
		t.Helper()
		before := idx.Stats()
		p := idx.PreparedCalls(ctx, req)
		r := p.LookupCalls(ctx, target, 2)
		if !r.Complete || len(r.Resolved) != 1 || len(r.Candidates) != 0 || r.Resolved[0].Line != line || r.Resolved[0].Path != "use.py" || idx.Stats() != before {
			t.Fatalf("unexpected graph selection or work %+v", r)
		}
		return p
	}
	build(3)
	old := lookup(2)
	// An occurrence staged while the graph was cold can settle after
	// the previous subscriber has retired. No original read authority is
	// retained, and the second projection must not replace the graph.
	build(3)
	if next := lookup(2); next.snapshot != old.snapshot || !old.ValidateCalls(ctx) {
		t.Fatal("late delivery discarded the live call projection")
	}
	replayed, p := idx.ReplayPrepared(ctx, req)
	if p == nil || !replayed.Coverage.Complete || len(p.LookupCalls(ctx, target, 2).Resolved) != 1 {
		t.Fatalf("late selection lost detached calls %+v", replayed)
	}
	denied := req
	denied.Manifest.Authorize = func(context.Context) bool { return false }
	hits := idx.Stats().Hits
	if _, got := idx.ReplayPrepared(ctx, denied); got != nil || idx.Stats().Hits != hits {
		t.Fatal("revoked authority replayed cached rows")
	}

	idx.evictBindings(func(v *callSnapshot) bool { return v == old.snapshot })
	if _, got := idx.ReplayPrepared(ctx, req); got != nil || old.ValidateCalls(ctx) || !idx.MayRecover(req) {
		t.Fatal("expired calls still valid or unrecoverable")
	}
	build(3)
	old = lookup(2)
	req.Manifest.Revision++
	req.Manifest.Files[1].OverlayBytes = []byte("\n" + use)
	build(4)
	lookup(3)
	if old.ValidateCalls(ctx) {
		t.Fatal("previous revision survived replacement")
	}
	// A new actor can reuse ordinary name rows but never borrow the old
	// actor's syntax or calls. The old syntax stays charged until cleared.
	old = lookup(3)
	req.Manifest.Visibility = "p:other:v"
	req.Manifest.BindingSession = "other"
	defer idx.ClearBindings("other")
	if idx.PreparedCalls(ctx, req) != nil {
		t.Fatal("detached calls crossed grants")
	}
	build(6)
	other := lookup(3)
	before := idx.Stats()
	idx.ClearBindings("s")
	if old.ValidateCalls(ctx) || !other.ValidateCalls(ctx) || idx.Stats().Bytes >= before.Bytes {
		t.Fatal("clear failed to release only the old actor")
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for _, e := range idx.entries {
		if rich := e.Value.(*captureCacheEntry).rich; rich != nil && rich.session == "s" {
			t.Fatal("inactive syntax still retained")
		}
	}
}
