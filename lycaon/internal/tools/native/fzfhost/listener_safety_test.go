package fzfhost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "fzfsock-*") //nolint:usetesting // short path keeps Unix socket sun_path under 104-byte OS limit
	testutil.FailErr(t, "mkdirtemp for socket", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestUnixSocketListenerUnsupportedPlatformPreservesTCP(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("linux supports held-parent atomic unix socket ownership")
	}
	dir := shortSocketDir(t)
	sockPath := filepath.Join(dir, "unsupported.sock")
	sentinel := []byte("untouched-on-non-linux")
	testutil.FailErr(t, "write sentinel file", os.WriteFile(sockPath, sentinel, 0o600))

	_, _, err := StartHostListener(context.Background(), HostListenerConfig{
		Addr: fzf.HostListenAddr{Sock: sockPath},
	})
	var ref *RefusalError
	if !errors.As(err, &ref) || ref.Code != "FZF_LISTEN_REFUSED" || ref.Reason != "unix_socket_unsupported_platform" {
		t.Fatalf("expected FZF_LISTEN_REFUSED/unix_socket_unsupported_platform, got %v", err)
	}
	got, readErr := os.ReadFile(sockPath)
	testutil.FailErr(t, "read untouched sentinel", readErr)
	if !bytes.Equal(got, sentinel) {
		t.Fatalf("sentinel modified: got %q, want %q", got, sentinel)
	}

	// Normal TCP listener continues to work independently on non-Linux hosts.
	tcpCloser, tcpAddr, tcpErr := StartHostListener(context.Background(), HostListenerConfig{
		Addr: fzf.HostListenAddr{Host: "127.0.0.1", Port: 0},
	})
	testutil.FailErr(t, "start tcp listener on non-linux", tcpErr)
	if tcpAddr == "" {
		t.Fatal("expected non-empty bound TCP address")
	}
	testutil.FailErr(t, "close tcp listener", tcpCloser.Close())
}

func TestUnixSocketListenerSafety(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("held-parent atomic unix socket tests require linux /proc/self/fd bind")
	}

	t.Run("preexisting_regular_file_refused_and_preserved", func(t *testing.T) {
		dir := shortSocketDir(t)
		sockPath := filepath.Join(dir, "existing.sock")
		sentinel := []byte("do-not-delete-regular-file")
		testutil.FailErr(t, "write regular file", os.WriteFile(sockPath, sentinel, 0o600))

		_, _, err := StartHostListener(context.Background(), HostListenerConfig{
			Addr: fzf.HostListenAddr{Sock: sockPath},
		})
		var ref *RefusalError
		if !errors.As(err, &ref) || ref.Code != "FZF_LISTEN_REFUSED" || ref.Reason != "socket_path_occupied" {
			t.Fatalf("expected FZF_LISTEN_REFUSED/socket_path_occupied, got %v", err)
		}
		got, readErr := os.ReadFile(sockPath)
		testutil.FailErr(t, "read preserved regular file", readErr)
		if !bytes.Equal(got, sentinel) {
			t.Fatalf("regular file modified: got %q, want %q", got, sentinel)
		}
	})

	t.Run("preexisting_symlink_refused_and_preserved", func(t *testing.T) {
		dir := shortSocketDir(t)
		target := filepath.Join(dir, "target.txt")
		sentinel := []byte("symlink-target-sentinel")
		testutil.FailErr(t, "write target", os.WriteFile(target, sentinel, 0o600))
		sockPath := filepath.Join(dir, "link.sock")
		testutil.FailErr(t, "create symlink", os.Symlink(target, sockPath))

		_, _, err := StartHostListener(context.Background(), HostListenerConfig{
			Addr: fzf.HostListenAddr{Sock: sockPath},
		})
		var ref *RefusalError
		if !errors.As(err, &ref) || ref.Code != "FZF_LISTEN_REFUSED" || ref.Reason != "socket_path_occupied" {
			t.Fatalf("expected FZF_LISTEN_REFUSED/socket_path_occupied, got %v", err)
		}
		info, lstatErr := os.Lstat(sockPath)
		testutil.FailErr(t, "lstat preserved symlink", lstatErr)
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected symlink preserved at %s, got mode %v", sockPath, info.Mode())
		}
		got, readErr := os.ReadFile(target)
		testutil.FailErr(t, "read preserved target", readErr)
		if !bytes.Equal(got, sentinel) {
			t.Fatalf("symlink target modified: got %q, want %q", got, sentinel)
		}
	})

	t.Run("replaced_before_close_never_unlinks_replacement", func(t *testing.T) {
		dir := shortSocketDir(t)
		sockPath := filepath.Join(dir, "replace.sock")
		closer, bound, err := StartHostListener(context.Background(), HostListenerConfig{
			Addr: fzf.HostListenAddr{Sock: sockPath},
		})
		testutil.FailErr(t, "start unix listener", err)
		if bound != sockPath {
			t.Fatalf("bound = %q, want %q", bound, sockPath)
		}

		// Replace the socket path with a regular file before Close.
		testutil.FailErr(t, "unlink original socket", os.Remove(sockPath))
		replacement := []byte("replacement-owner-data")
		testutil.FailErr(t, "write replacement file", os.WriteFile(sockPath, replacement, 0o600))

		testutil.FailErr(t, "close listener", closer.Close())
		got, readErr := os.ReadFile(sockPath)
		testutil.FailErr(t, "read replacement after close", readErr)
		if !bytes.Equal(got, replacement) {
			t.Fatalf("replacement file altered or removed: got %q, want %q", got, replacement)
		}
	})

	t.Run("concurrent_listeners_same_path_only_one_wins", func(t *testing.T) {
		dir := shortSocketDir(t)
		sockPath := filepath.Join(dir, "race.sock")

		var wg sync.WaitGroup
		var wins atomic.Int32
		var winnerCloser io.Closer
		var mu sync.Mutex
		start := make(chan struct{})

		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				c, _, err := StartHostListener(context.Background(), HostListenerConfig{
					Addr: fzf.HostListenAddr{Sock: sockPath},
				})
				if err == nil {
					wins.Add(1)
					mu.Lock()
					winnerCloser = c
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()

		if wins.Load() != 1 {
			t.Fatalf("expected exactly 1 winning listener, got %d", wins.Load())
		}
		if _, err := os.Lstat(sockPath); err != nil {
			t.Fatalf("loser must not remove winner socket: %v", err)
		}
		testutil.FailErr(t, "close winning listener", winnerCloser.Close())
		if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected winner socket removed on Close, stat err=%v", err)
		}
	})

	t.Run("cancellation_shuts_down_and_cleans_owned_socket", func(t *testing.T) {
		dir := shortSocketDir(t)
		sockPath := filepath.Join(dir, "cancel.sock")
		ctx, cancel := context.WithCancel(context.Background())

		_, _, err := StartHostListener(ctx, HostListenerConfig{
			Addr: fzf.HostListenAddr{Sock: sockPath},
		})
		testutil.FailErr(t, "start cancellable unix listener", err)

		cancel()
		testutil.WaitFor(t, "cancelled unix socket removal", func() bool {
			_, statErr := os.Lstat(sockPath)
			return errors.Is(statErr, os.ErrNotExist)
		})
	})

	t.Run("parent_dir_renamed_cleanup_uses_held_parent_fd", func(t *testing.T) {
		base := shortSocketDir(t)
		origParent := filepath.Join(base, "a")
		movedParent := filepath.Join(base, "b")
		testutil.FailErr(t, "mkdir orig parent", os.Mkdir(origParent, 0o700))
		sockPath := filepath.Join(origParent, "held.sock")

		closer, _, err := StartHostListener(context.Background(), HostListenerConfig{
			Addr: fzf.HostListenAddr{Sock: sockPath},
		})
		testutil.FailErr(t, "start held-parent unix listener", err)

		// Rename the parent directory and place an unrelated regular file at the old pathname.
		testutil.FailErr(t, "rename parent dir", os.Rename(origParent, movedParent))
		testutil.FailErr(t, "recreate orig parent", os.Mkdir(origParent, 0o700))
		decoy := []byte("decoy-at-old-pathname")
		testutil.FailErr(t, "write decoy at old pathname", os.WriteFile(sockPath, decoy, 0o600))

		testutil.FailErr(t, "close held-parent listener", closer.Close())

		// Owned socket inside movedParent was removed via held parent fd.
		if _, statErr := os.Lstat(filepath.Join(movedParent, "held.sock")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected owned socket removed from renamed parent via held fd, stat err=%v", statErr)
		}
		// Unrelated decoy at the old pathname was never touched.
		got, readErr := os.ReadFile(sockPath)
		testutil.FailErr(t, "read untouched decoy", readErr)
		if !bytes.Equal(got, decoy) {
			t.Fatalf("decoy at old pathname altered: got %q, want %q", got, decoy)
		}
	})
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
		LiveListenGrant: func(context.Context) confine.LocalNetworkGrant {
			return confine.LocalNetworkGrant{Listen: true, ListenPorts: []uint16{18443}}
		},
	})
	_, err = StartSession(context.Background(), SessionConfig{
		Argv:          []string{"fzf", "--listen", "127.0.0.1:0"},
		Cwd:           dir,
		Input:         strings.NewReader("alpha\n"),
		HostAuthority: restrictedAuth,
	})
	var ref *RefusalError
	if !errors.As(err, &ref) || ref.Code != "FZF_LISTEN_REFUSED" || ref.Reason != "ephemeral_port_not_granted" {
		t.Fatalf("dynamic port 0 with restricted ListenPorts = %v, want FZF_LISTEN_REFUSED/ephemeral_port_not_granted", err)
	}

	// 2. Live revocation shuts down idle listener AND cancels active child execution.
	var denials atomic.Int32
	var listenGranted atomic.Bool
	listenGranted.Store(true)

	childStarted := make(chan context.Context, 1)
	release := make(chan struct{})
	liveAuth := NewHostAuthority(HostAuthorityConfig{
		ToolContext: tctx,
		Paths:       paths,
		AllowedRoot: dir,
		LiveListenGrant: func(context.Context) confine.LocalNetworkGrant {
			granted := listenGranted.Load()
			if !granted {
				denials.Add(1)
			}
			return confine.LocalNetworkGrant{Listen: granted}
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
	listeners := append([]io.Closer(nil), liveAuth.listeners...)
	liveAuth.mu.Unlock()
	if len(listeners) != 1 {
		t.Fatalf("tracked listeners = %d", len(listeners))
	}
	listener, ok := listeners[0].(*hostListener)
	if !ok {
		t.Fatalf("listener type %T", listeners[0])
	}

	// Exercise the real session callback so only revocation can cancel the child.
	written := make(chan struct{})
	defer func() { close(release); <-written }()
	go func() { defer close(written); _, _ = p.Write([]byte{0x19}) }()
	child := testutil.Receive(t, "Ctrl-Y starts the command", childStarted)
	if child.Err() != nil {
		t.Fatal("command was already cancelled")
	}
	listenGranted.Store(false)
	code, err := p.Session().Wait()
	if code != fzf.ExitInterrupt || err != nil {
		t.Fatalf("revoked session = %d, %v", code, err)
	}
	if !errors.Is(child.Err(), context.Canceled) {
		t.Fatalf("live child after session revocation: %v", child.Err())
	}
	testutil.AwaitClosed(t, "listener stopped serving", listener.done)
	testutil.AwaitClosed(t, "command returned after cancellation", written)
	// No requests are in flight. The first denied idle check must revoke the session.
	if got := denials.Load(); got != 1 {
		t.Fatalf("idle listener observed %d denials, want revocation on the first", got)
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
	if !errors.As(err, &ref) || ref.Code != "FZF_POPUP_REFUSED" || ref.Reason != "no_launch_plan" {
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
