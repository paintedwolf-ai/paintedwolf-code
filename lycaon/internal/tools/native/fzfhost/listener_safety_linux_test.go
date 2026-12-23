//go:build linux

package fzfhost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestUnixSocketListenerSafety(t *testing.T) {
	t.Run("preexisting_regular_file_refused_and_preserved", func(t *testing.T) {
		dir := shortSocketDir(t)
		sockPath := filepath.Join(dir, "existing.sock")
		sentinel := []byte("do-not-delete-regular-file")
		testutil.FailErr(t, "write regular file", os.WriteFile(sockPath, sentinel, 0o600))

		_, _, err := StartHostListener(context.Background(), HostListenerConfig{
			Addr: fzf.HostListenAddr{Sock: sockPath},
		})
		var ref *RefusalError
		if !errors.As(err, &ref) || ref.Code != policycode.FzfListenRefused || ref.Reason != "socket_path_occupied" {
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
		if !errors.As(err, &ref) || ref.Code != policycode.FzfListenRefused || ref.Reason != "socket_path_occupied" {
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
