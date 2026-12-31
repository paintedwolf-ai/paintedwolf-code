package logscli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lycaon/lycaon/internal/logview"
)

func TestIsTerminalWriterUsesSuppliedDestination(t *testing.T) {
	if isTerminalWriter(nil) {
		t.Fatal("isTerminalWriter(nil) = true, want false")
	}
	var nilFile *os.File
	if isTerminalWriter(nilFile) {
		t.Fatal("isTerminalWriter((*os.File)(nil)) = true, want false")
	}
	var buf bytes.Buffer
	if isTerminalWriter(&buf) {
		t.Fatal("isTerminalWriter(&bytes.Buffer{}) = true, want false")
	}

	regularFile, err := os.CreateTemp(t.TempDir(), "logscli-out-*")
	if err != nil {
		t.Fatalf("create regular output file: %v", err)
	}
	defer func() { _ = regularFile.Close() }()
	if isTerminalWriter(regularFile) {
		t.Fatal("isTerminalWriter(regular file) = true, want false")
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("create pipe: %v", err)
	}
	defer func() {
		_ = r.Close()
		_ = w.Close()
	}()
	if isTerminalWriter(w) {
		t.Fatal("isTerminalWriter(pipe writer) = true, want false")
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer func() { _ = devNull.Close() }()
	if isTerminalWriter(devNull) || logview.IsTTY(devNull) {
		t.Fatalf("isTerminalWriter(%s) = %v, IsTTY = %v, want false for non-terminal char device", os.DevNull, isTerminalWriter(devNull), logview.IsTTY(devNull))
	}

	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("pty.Open unavailable: %v", err)
	}
	defer func() {
		_ = ptmx.Close()
		_ = tty.Close()
	}()
	if !isTerminalWriter(tty) || !logview.IsTTY(tty) {
		t.Fatalf("isTerminalWriter(pty) = %v, IsTTY = %v, want true", isTerminalWriter(tty), logview.IsTTY(tty))
	}
}

func TestColorEnabledFollowsSuppliedWriter(t *testing.T) {
	cfg := logview.Config{Color: "auto"}
	var f flags

	var buf bytes.Buffer
	if f.colorEnabled(cfg, &buf) {
		t.Fatal("colorEnabled(auto, &bytes.Buffer{}) = true, want false")
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer func() { _ = devNull.Close() }()
	if f.colorEnabled(cfg, devNull) {
		t.Fatalf("colorEnabled(auto, %s) = true, want false", os.DevNull)
	}

	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("pty.Open unavailable: %v", err)
	}
	defer func() {
		_ = ptmx.Close()
		_ = tty.Close()
	}()
	if !f.colorEnabled(cfg, tty) {
		t.Fatal("colorEnabled(auto, pty) = false, want true")
	}
}

func TestBareRunWithOptionsUsesNonTerminalDestination(t *testing.T) {
	dir := t.TempDir()
	appendLine(t, filepath.Join(dir, "sessions.jsonl"), `{"ts":"2026-12-28T10:00:00Z","session_id":"s1","agent_type":"coordinator","event":"start"}`+"\n")

	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Skipf("pty.Open unavailable: %v", err)
	}
	defer func() {
		_ = ptmx.Close()
		_ = tty.Close()
	}()

	origStdout := os.Stdout
	origStdin := os.Stdin
	defer func() {
		os.Stdout = origStdout
		os.Stdin = origStdin
	}()

	// Arrangement 1: process os.Stdout is a real PTY, while the supplied writer
	// is non-terminal (buffer and regular file). Bare invocation must follow the
	// supplied writer and emit the static summary rather than opening the TUI.
	os.Stdout = tty

	var buf bytes.Buffer
	if err := runWithFollowHooks(&buf, followHooks{}, "pw-logs", []string{"--dir", dir, "--no-color"}); err != nil {
		t.Fatalf("runWithOptions bare invocation to buffer: %v", err)
	}
	if !strings.Contains(buf.String(), "coordinator") {
		t.Fatalf("bare invocation buffer output missing session summary:\n%s", buf.String())
	}

	outFile, err := os.CreateTemp(t.TempDir(), "logscli-bare-*")
	if err != nil {
		t.Fatalf("create output file: %v", err)
	}
	defer func() { _ = outFile.Close() }()
	if err := runWithFollowHooks(outFile, followHooks{}, "pw-logs", []string{"--dir", dir, "--no-color"}); err != nil {
		t.Fatalf("runWithOptions bare invocation to file: %v", err)
	}
	got, err := os.ReadFile(outFile.Name())
	if err != nil {
		t.Fatalf("read output file: %v", err)
	}
	if !strings.Contains(string(got), "coordinator") {
		t.Fatalf("bare invocation file output missing session summary:\n%s", string(got))
	}

	// Arrangement 2: process os.Stdout is a non-TTY pipe, while the supplied
	// writer is a real PTY. Bare invocation must select the interactive TUI
	// route (writing alt-screen output to os.Stdout) instead of the static view.
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatalf("create pipe: %v", err)
	}
	defer func() {
		_ = pipeR.Close()
		_ = pipeW.Close()
	}()
	os.Stdout = pipeW
	os.Stdin = tty

	pipeOutCh := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(pipeR)
		pipeOutCh <- string(data)
	}()

	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				_, _ = ptmx.Write([]byte("q"))
			}
		}
	}()

	runErr := runWithFollowHooks(tty, followHooks{}, "pw-logs", []string{"--dir", dir, "--no-color"})
	close(done)
	_ = pipeW.Close()
	pipeOut := <-pipeOutCh
	if runErr != nil {
		t.Fatalf("runWithOptions bare invocation to PTY: %v", runErr)
	}
	if !strings.Contains(pipeOut, "\x1b[?1049h") {
		t.Fatalf("bare invocation to PTY did not launch interactive TUI (alt-screen sequence absent from stdout): %q", pipeOut)
	}
}
