package fzfhost

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watchers"
)

// A request that was admitted before the withdrawal and is still being read
// must not act after it, and nobody can connect any more.
func TestListenerActsOnNothingOnceWithdrawalReturns(t *testing.T) {
	var granted, served atomic.Bool
	granted.Store(true)
	var ended watchers.Set
	listener, err := startHostListener(t.Context(), hostListenerConfig{
		Addr: fzf.HostListenAddr{Host: "127.0.0.1"},
		CheckAuthority: func(context.Context, fzf.HostListenAddr) error {
			if granted.Load() {
				return nil
			}
			return errors.New("withdrawn")
		},
		WatchAuthority: ended.Watch,
		OnActions:      func(string) error { served.Store(true); return nil },
	})
	testutil.FailErr(t, "start listener", err)
	defer func() { _ = listener.Close() }()

	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", listener.addr)
	testutil.FailErr(t, "connect", err)
	defer func() { _ = conn.Close() }()
	_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: listener\r\nContent-Length: 4\r\nExpect: 100-continue\r\n\r\n")
	testutil.FailErr(t, "send headers", err)
	replies := bufio.NewReader(conn)
	// The server asks for the body only once the handler is reading it.
	interim, err := http.ReadResponse(replies, nil)
	testutil.FailErr(t, "read interim response", err)
	_ = interim.Body.Close()
	if interim.StatusCode != http.StatusContinue {
		t.Fatalf("interim status = %d", interim.StatusCode)
	}

	granted.Store(false)
	ended.Announce()

	if late, dialErr := dialer.DialContext(t.Context(), "tcp", listener.addr); dialErr == nil {
		_ = late.Close()
		t.Error("listener accepted a connection after its permission was withdrawn")
	}
	_, err = io.WriteString(conn, "down")
	testutil.FailErr(t, "send body", err)
	reply, err := http.ReadResponse(replies, nil)
	testutil.FailErr(t, "read response", err)
	_ = reply.Body.Close()
	if reply.StatusCode != http.StatusForbidden || served.Load() {
		t.Fatalf("request after withdrawal: status %d, served %v", reply.StatusCode, served.Load())
	}
}

type announcedBranch struct {
	testutil.CompleteBranchWorkspace
	gone         atomic.Bool
	incarnations *branchgen.Registry
}

func (b *announcedBranch) ValidateMeta(context.Context) error {
	if b.gone.Load() {
		return errors.New("branch removed")
	}
	return nil
}

func (b *announcedBranch) Watch(changed func()) func() {
	return b.incarnations.Subscribe(func(string) { changed() })
}

// Every fact behind the permission ends the listener and its session.
func TestListenerEndsWithEachFactItDependsOn(t *testing.T) {
	type fixture struct {
		history projectroot.History
		root    projectroot.RootRef
		granted atomic.Bool
		ended   watchers.Set
		branch  *announcedBranch
	}
	for name, withdraw := range map[string]func(*fixture){
		"grant": func(f *fixture) {
			f.granted.Store(false)
			f.ended.Announce()
		},
		"root detached": func(f *fixture) {
			f.history.Record("project", []projectroot.RootRef{f.root}, nil)
		},
		"root moved": func(f *fixture) {
			moved := f.root
			moved.Path += "-moved"
			f.history.Record("project", []projectroot.RootRef{f.root}, []projectroot.RootRef{moved})
		},
		"worker branch": func(f *fixture) {
			f.branch.gone.Store(true)
			f.branch.incarnations.Advance(f.root.Path)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			f := &fixture{
				root:   projectroot.RootRef{ID: "main", Path: dir, IsPrimary: true},
				branch: &announcedBranch{incarnations: branchgen.New()},
			}
			f.granted.Store(true)
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "session", ProjectID: "project"},
				Source: tools.InvocationSource{
					Roots:       []projectroot.RootRef{f.root},
					RootHistory: f.history.View("project"),
				},
			}
			paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tctx, dir)
			testutil.FailErr(t, "program paths", err)
			tctx.Source.WorkerBranchRoot = dir
			tctx.Source.BranchWorkspace = f.branch
			cfg := HostAuthorityConfig{
				ToolContext: tctx,
				Paths:       paths,
				AllowedRoot: dir,
				ListenGrant: ListenGrant{
					Current: func(context.Context) confine.LocalNetworkGrant {
						return confine.LocalNetworkGrant{Listen: f.granted.Load()}
					},
					Watch: f.ended.Watch,
				},
			}
			cfg.Launch.CurrentAuthority = func(ctx context.Context) error {
				return tools.ValidateWorkerBranch(ctx, tctx)
			}
			p, err := StartSession(t.Context(), SessionConfig{
				Argv:          []string{"fzf", "--listen", "127.0.0.1:0"},
				Cwd:           dir,
				Input:         strings.NewReader("alpha\n"),
				HostAuthority: NewHostAuthority(cfg),
			})
			testutil.FailErr(t, "start session", err)
			drained := drainReader(p)
			defer func() { _ = p.Close(); <-drained }()

			withdraw(f)

			var dialer net.Dialer
			if conn, dialErr := dialer.DialContext(t.Context(), "tcp", p.Session().ListenAddr()); dialErr == nil {
				_ = conn.Close()
				t.Fatal("listener accepted a connection after the withdrawal returned")
			}
			if code, waitErr := p.Session().Wait(); code != fzf.ExitInterrupt || waitErr != nil {
				t.Fatalf("session = %d, %v", code, waitErr)
			}
		})
	}
}
