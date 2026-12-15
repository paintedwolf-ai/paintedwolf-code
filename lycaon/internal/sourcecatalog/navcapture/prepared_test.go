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
	for _, mode := range []string{"clear", "root", "scope", "budget"} {
		t.Run(mode, func(t *testing.T) {
			idx := NewCaptureIndex(nil, nil, 0, 0)
			root := t.TempDir()
			var stale, revoked atomic.Bool
			m := CaptureManifest{RootPath: root, RootID: "r", ViewID: "v", ScopeID: "p", BindingSession: "s", Visibility: "p:s:v", Revision: 4, Enumerated: true,
				Authorize: func(context.Context) bool { return !revoked.Load() }, BindingCurrent: func() bool { return !stale.Load() },
				Files: []PinnedFile{{RootID: "r", RootPath: root, Path: "a.py", OverlayBytes: []byte(decl)}, {RootID: "r", RootPath: root, Path: "use.py", OverlayBytes: []byte(use)}}}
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
				if !r.Complete || len(r.Resolved) != 1 || r.Resolved[0].Path != "use.py" {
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
			case "clear":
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
