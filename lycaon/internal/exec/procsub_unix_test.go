//go:build unix

package exec

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func sendFIFO(t *testing.T, path, data string) {
	t.Helper()
	// Nonblocking open proves a reader was already present at publication.
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	testutil.FailErr(t, "open child writer", err)
	f := os.NewFile(uintptr(fd), path)
	_, err = io.WriteString(f, data)
	testutil.FailErr(t, "close child writer", f.Close())
	testutil.FailErr(t, "write substitution", err)
}

func TestOutputFIFOQueuedBeforeRelayStarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output")
	testutil.FailErr(t, "create output", unix.Mkfifo(path, 0o600))
	out, err := openOutputFIFO(path)
	testutil.FailErr(t, "bind output", err)
	t.Cleanup(out.close)
	data := "queued\x00before cleanup\n"
	sendFIFO(t, path, data)
	testutil.FailErr(t, "signal cleanup", out.stop.Close())
	var got bytes.Buffer
	testutil.FailErr(t, "drain after child exit and cleanup", out.drain(&got))
	if got.String() != data {
		t.Fatalf("drained %q, want %q", got.String(), data)
	}
}

func TestProcessSubstitutionOutputLifecycle(t *testing.T) {
	dir := t.TempDir()
	in, x := io.Pipe()
	empty, y := io.Pipe()
	unused, z := io.Pipe()
	paths, cleanup, err := BindProcessSubstitutions(dir, []ProcessSubstitutionStream{
		{Writer: x}, {Writer: y}, {Writer: z}, {Reader: io.NopCloser(strings.NewReader("input"))},
	})
	testutil.FailErr(t, "bind substitutions", err)
	t.Cleanup(cleanup)
	sendFIFO(t, paths[0], "output")
	sendFIFO(t, paths[1], "")
	// Both EOFs must arrive while the external command can still open input.
	for reader, want := range map[*io.PipeReader]string{in: "output", empty: ""} {
		got, err := io.ReadAll(reader)
		testutil.FailErr(t, "read output before cleanup", err)
		if string(got) != want {
			t.Fatalf("output %q, want %q", got, want)
		}
	}
	got, err := os.ReadFile(paths[3])
	testutil.FailErr(t, "read input", err)
	if string(got) != "input" {
		t.Fatalf("input %q", got)
	}
	testutil.FailErr(t, "unlink unused output", os.Remove(paths[2]))
	cleanup()
	if _, err := unused.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("unused output ended with %v", err)
	}
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "inspect cleanup", err)
	if len(entries) != 0 {
		t.Fatalf("retained FIFOs %v", entries)
	}
}

type failedOutput struct {
	err    error
	closed chan error
}

func (w failedOutput) Write([]byte) (int, error) { return 0, w.err }
func (w failedOutput) CloseWithError(err error) error {
	w.closed <- err
	return nil
}

func TestProcessSubstitutionOutputRelayFailure(t *testing.T) {
	dst := failedOutput{err: errors.New("failed transfer"), closed: make(chan error, 1)}
	paths, cleanup, err := BindProcessSubstitutions(t.TempDir(), []ProcessSubstitutionStream{{Writer: dst}})
	testutil.FailErr(t, "bind output", err)
	t.Cleanup(cleanup)
	sendFIFO(t, paths[0], "incomplete")
	if err := <-dst.closed; !errors.Is(err, dst.err) {
		t.Fatalf("relay terminated with %v, want transfer failure", err)
	}
}

func TestProcessSubstitutionSetupIsAtomic(t *testing.T) {
	dir := t.TempDir()
	r, w := io.Pipe()
	defer func() { _ = r.Close(); _ = w.Close() }()
	paths, cleanup, err := BindProcessSubstitutions(dir, []ProcessSubstitutionStream{
		{Reader: r}, {Writer: w}, {Reader: r, Writer: w},
	})
	if err == nil || paths != nil || cleanup != nil {
		t.Fatal("published a partially prepared binding")
	}
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "inspect setup rollback", err)
	if len(entries) != 0 {
		t.Fatalf("retained FIFOs after setup failure: %v", entries)
	}
}
