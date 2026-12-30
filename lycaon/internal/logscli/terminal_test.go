package logscli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	if got, want := isTerminalWriter(devNull), logview.IsTTY(devNull); got != want {
		t.Fatalf("isTerminalWriter(%s) = %v, want %v", os.DevNull, got, want)
	}
}

func TestBareRunWithOptionsUsesNonTerminalDestination(t *testing.T) {
	dir := t.TempDir()
	appendLine(t, filepath.Join(dir, "sessions.jsonl"), `{"ts":"2026-12-28T10:00:00Z","session_id":"s1","agent_type":"coordinator","event":"start"}`+"\n")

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
}
