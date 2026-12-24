package fzfhost

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watchers"
)

func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "fzfsock-*") //nolint:usetesting // short path keeps Unix socket sun_path under 104-byte OS limit
	testutil.FailErr(t, "mkdirtemp for socket", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestListenerDynamicPortRestrictionsAndLiveGetPostRevocation(t *testing.T) {
	dir := t.TempDir()
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-dyn", ProjectID: "proj-dyn"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
	}
	paths, err := projectpaths.NewProgramPaths(context.Background(), nil, tctx, dir)
	testutil.FailErr(t, "program paths", err)

	// 1. Dynamic port 0 must be refused when ListenPorts restricts ports.
	restrictedAuth := NewHostAuthority(HostAuthorityConfig{
		ToolContext: tctx,
		Paths:       paths,
		AllowedRoot: dir,
		ListenGrant: ListenGrant{Current: func(context.Context) confine.LocalNetworkGrant {
			return confine.LocalNetworkGrant{Listen: true, ListenPorts: []uint16{18443}}
		}},
	})
	_, err = StartSession(context.Background(), SessionConfig{
		Argv:          []string{"fzf", "--listen", "127.0.0.1:0"},
		Cwd:           dir,
		Input:         strings.NewReader("alpha\n"),
		HostAuthority: restrictedAuth,
	})
	var ref *RefusalError
	if !errors.As(err, &ref) || ref.Code != policycode.FzfListenRefused || ref.Reason != "ephemeral_port_not_granted" {
		t.Fatalf("dynamic port 0 with restricted ListenPorts = %v, want FZF_LISTEN_REFUSED/ephemeral_port_not_granted", err)
	}

	// 2. Live revocation shuts down idle listener AND cancels active child execution.
	var denials atomic.Int32
	var listenGranted atomic.Bool
	listenGranted.Store(true)
	var grantEnded watchers.Set

	childStarted := make(chan context.Context, 1)
	release := make(chan struct{})
	liveAuth := NewHostAuthority(HostAuthorityConfig{
		ToolContext: tctx,
		Paths:       paths,
		AllowedRoot: dir,
		ListenGrant: ListenGrant{
			Current: func(context.Context) confine.LocalNetworkGrant {
				granted := listenGranted.Load()
				if !granted {
					denials.Add(1)
				}
				return confine.LocalNetworkGrant{Listen: granted}
			},
			Watch: grantEnded.Watch,
		},
		ExecRunner: func(ctx context.Context, _, _ string, _ map[string]string) ([]byte, int, error) {
			childStarted <- ctx
			select {
			case <-ctx.Done():
			case <-release:
			}
			return nil, 130, ctx.Err()
		},
	})

	p, err := StartSession(context.Background(), SessionConfig{
		Argv:          []string{"fzf", "--listen", "127.0.0.1:0", "--bind", "ctrl-y:execute-silent(echo {})"},
		Cwd:           dir,
		Input:         strings.NewReader("alpha\nbeta\n"),
		HostAuthority: liveAuth,
	})
	testutil.FailErr(t, "start live listener session", err)
	outCh := drainReader(p)
	defer func() {
		_ = p.Close()
		<-outCh
	}()

	addr := p.Session().ListenAddr()
	if addr == "" {
		t.Fatal("expected active listen address")
	}

	// GET succeeds while granted.
	client := &http.Client{}
	getReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/", nil)
	testutil.FailErr(t, "new GET request", err)
	resp, err := client.Do(getReq)
	testutil.FailErr(t, "initial GET", err)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial GET status = %d, want 200", resp.StatusCode)
	}

	// Capture the actual serving loop, not a later connection to a reused port.
	liveAuth.mu.Lock()
	listeners := slices.Clone(liveAuth.listeners)
	liveAuth.mu.Unlock()
	if len(listeners) != 1 {
		t.Fatalf("tracked listeners = %d", len(listeners))
	}
	listener := listeners[0]

	// Exercise the real session callback so only revocation can cancel the child.
	written := make(chan struct{})
	defer func() { close(release); <-written }()
	go func() { defer close(written); _, _ = p.Write([]byte{0x19}) }()
	child := testutil.Receive(t, "Ctrl-Y starts the command", childStarted)
	if child.Err() != nil {
		t.Fatal("command was already cancelled")
	}
	listenGranted.Store(false)
	grantEnded.Announce()
	code, err := p.Session().Wait()
	if code != fzf.ExitInterrupt || err != nil {
		t.Fatalf("revoked session = %d, %v", code, err)
	}
	if !errors.Is(child.Err(), context.Canceled) {
		t.Fatalf("live child after session revocation: %v", child.Err())
	}
	testutil.AwaitClosed(t, "listener stopped serving", listener.done)
	testutil.AwaitClosed(t, "command returned after cancellation", written)
	// No requests are in flight, so only the announcement asks.
	if got := denials.Load(); got != 1 {
		t.Fatalf("withdrawal asked %d times, want once", got)
	}
}

func TestOpenPopupExecutesAdmittedHelperAndRecordsReceipt(t *testing.T) {
	dir := t.TempDir()
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-pop", ProjectID: "proj-pop"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
	}
	paths, err := projectpaths.NewProgramPaths(context.Background(), nil, tctx, dir)
	testutil.FailErr(t, "program paths", err)

	// 1. Admitted popup with TMUX + no LaunchPlan and no popupRunner must fail closed (never simulate success).
	noPlanAuth := NewHostAuthority(HostAuthorityConfig{
		ToolContext: tctx,
		Paths:       paths,
		AllowedRoot: dir,
		AllowPopup:  true,
	})
	_, err = StartSession(context.Background(), SessionConfig{
		Argv:          []string{"fzf", "--tmux"},
		Cwd:           dir,
		Env:           map[string]string{"TMUX": "/tmp/tmux-1000/default,123,0"},
		HostAuthority: noPlanAuth,
		staticHelperLookup: func(name string, _ map[string]string) (string, error) {
			return "/usr/bin/" + name, nil
		},
	})
	var ref *RefusalError
	if !errors.As(err, &ref) || ref.Code != policycode.FzfPopupRefused || ref.Reason != "no_launch_plan" {
		t.Fatalf("popup without launch plan = %v, want FZF_POPUP_REFUSED/no_launch_plan", err)
	}

	// 2. Admitted popup with real popupRunner captures selection, cleans temp dir, and records ChildReceipt.
	admittedAuth := NewHostAuthority(HostAuthorityConfig{
		ToolContext: tctx,
		Paths:       paths,
		AllowedRoot: dir,
		AllowPopup:  true,
	})
	var seenArgs []string
	p, err := StartSession(context.Background(), SessionConfig{
		Argv:          []string{"fzf", "--tmux", "center,50%"},
		Cwd:           dir,
		Env:           map[string]string{"TMUX": "/tmp/tmux-1000/default,123,0"},
		HostAuthority: admittedAuth,
		staticHelperLookup: func(name string, _ map[string]string) (string, error) {
			return "/usr/bin/" + name, nil
		},
		popupRunner: func(_ context.Context, _ string, args []string, _ map[string]string) ([]byte, int, error) {
			seenArgs = append([]string(nil), args...)
			return []byte("selected-from-popup.go\n"), 0, nil
		},
	})
	testutil.FailErr(t, "start admitted popup", err)
	outCh := drainReader(p)
	testutil.FailErr(t, "wait admitted popup", p.Wait())
	out := <-outCh
	if out != "selected-from-popup.go\n" {
		t.Fatalf("popup output = %q, want %q", out, "selected-from-popup.go\n")
	}
	if len(seenArgs) < 2 || seenArgs[0] != "display-popup" || seenArgs[1] != "-E" {
		t.Fatalf("unexpected tmux popup args: %v", seenArgs)
	}
	receipts := p.ChildReceipts()
	if len(receipts) != 1 || receipts[0].Kind != "popup" || receipts[0].ExitCode != 0 || receipts[0].StdoutBytes != len("selected-from-popup.go\n") {
		t.Fatalf("unexpected popup child receipts: %+v", receipts)
	}
	if _, statErr := os.Stat(p.TempDir()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected temp dir cleaned after popup exit, stat err=%v", statErr)
	}
}
