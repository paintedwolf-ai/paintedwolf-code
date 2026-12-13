//go:build darwin || linux

package fseffect

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func shortSocketTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "fsesock-*") //nolint:usetesting // short path keeps Unix sun_path under 104-byte OS limit
	testutil.FailErr(t, "mkdirtemp for socket test", err)
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
		_ = os.RemoveAll(dir)
	})
	return dir
}

func TestHeldSocketParentBindParentChangeAndReplacement(t *testing.T) {
	t.Run("parent_renamed_before_bind_still_binds_in_held_parent", func(t *testing.T) {
		base := shortSocketTestDir(t)
		origParent := filepath.Join(base, "a")
		movedParent := filepath.Join(base, "b")
		testutil.FailErr(t, "mkdir orig parent", os.Mkdir(origParent, 0o700))
		sockPath := filepath.Join(origParent, "held.sock")

		held, err := OpenSocketParent(sockPath)
		testutil.FailErr(t, "open socket parent", err)
		defer func() { _ = held.Close() }()

		ln, err := held.ListenUnix(context.Background(), SocketBindHooks{
			BeforeBind: func() {
				testutil.FailErr(t, "rename orig parent", os.Rename(origParent, movedParent))
				testutil.FailErr(t, "create imposter orig parent", os.Mkdir(origParent, 0o700))
			},
		})
		testutil.FailErr(t, "listen unix after parent rename", err)
		defer func() { _ = ln.Close() }()

		// Bound inside the pinned parent (movedParent), never inside the imposter directory.
		if _, statErr := os.Lstat(filepath.Join(movedParent, "held.sock")); statErr != nil {
			t.Fatalf("expected socket bound in held moved parent: %v", statErr)
		}
		if _, statErr := os.Lstat(sockPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("imposter parent must not receive bound socket, stat err=%v", statErr)
		}

		testutil.FailErr(t, "remove owned socket from moved parent", held.RemoveOwned())
		if _, statErr := os.Lstat(filepath.Join(movedParent, "held.sock")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected owned socket removed from moved parent, stat err=%v", statErr)
		}
	})

	t.Run("foreign_socket_appearing_before_publish_refuses_and_cleans_temp", func(t *testing.T) {
		dir := shortSocketTestDir(t)
		sockPath := filepath.Join(dir, "race.sock")

		held, err := OpenSocketParent(sockPath)
		testutil.FailErr(t, "open socket parent", err)
		defer func() { _ = held.Close() }()

		var foreignLn net.Listener
		defer func() {
			if foreignLn != nil {
				_ = foreignLn.Close()
			}
		}()

		_, err = held.ListenUnix(context.Background(), SocketBindHooks{
			BeforePublish: func() {
				var lc net.ListenConfig
				var listenErr error
				foreignLn, listenErr = lc.Listen(context.Background(), "unix", sockPath)
				testutil.FailErr(t, "bind foreign socket during publish window", listenErr)
			},
		})
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected os.ErrExist when foreign socket appears before publish, got %v", err)
		}

		// Foreign socket must remain intact and zero temporary .s-*.tmp files may leak.
		info, lstatErr := os.Lstat(sockPath)
		testutil.FailErr(t, "lstat foreign socket", lstatErr)
		if info.Mode()&os.ModeSocket == 0 {
			t.Fatalf("expected foreign socket preserved, got mode %v", info.Mode())
		}
		entries, readErr := os.ReadDir(dir)
		testutil.FailErr(t, "readdir after failed publish", readErr)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".s-") {
				t.Fatalf("leaked temp socket %q after failed publish", e.Name())
			}
		}
	})

	t.Run("removal_failure_is_propagated_not_discarded", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory write permission check")
		}
		base := shortSocketTestDir(t)
		dir := filepath.Join(base, "ro")
		testutil.FailErr(t, "mkdir ro dir", os.Mkdir(dir, 0o700))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		sockPath := filepath.Join(dir, "failrm.sock")
		held, err := OpenSocketParent(sockPath)
		testutil.FailErr(t, "open socket parent", err)
		defer func() { _ = held.Close() }()

		ln, err := held.ListenUnix(context.Background())
		testutil.FailErr(t, "listen unix", err)
		defer func() { _ = ln.Close() }()

		// Deny write permission on parent directory so quarantine/unlink must fail.
		testutil.FailErr(t, "chmod dir read-only", os.Chmod(dir, 0o500))
		if rmErr := held.RemoveOwned(); rmErr == nil {
			t.Fatal("expected RemoveOwned error in read-only parent directory, got nil")
		}

		// Restore write permission and verify cleanup succeeds.
		testutil.FailErr(t, "restore dir writable", os.Chmod(dir, 0o700))
		testutil.FailErr(t, "remove owned after chmod restore", held.RemoveOwned())
	})
}
