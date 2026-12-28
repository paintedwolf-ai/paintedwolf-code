//go:build unix

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDecideExportRejectsFIFODestinationWithoutTruncatingEarlierOutput(t *testing.T) {
	f := newExportFixture(t)
	f.receipt(t, f.root.ID, "u1", `{"host":"coordinator","user":"hello"}`, `{"floor":["read"],"candidates":{"loadable":["jq_edit"]}}`)

	dir := t.TempDir()
	sentinelPath := filepath.Join(dir, "sentinel.jsonl")
	sentinel := []byte("PREEXISTING-BEFORE-FIFO\n")
	testutil.FailErr(t, "write sentinel", os.WriteFile(sentinelPath, sentinel, 0o600))

	fifoPath := filepath.Join(dir, "named.fifo")
	testutil.FailErr(t, "mkfifo", syscall.Mkfifo(fifoPath, 0o600))

	stdout, runErr := captureDecideExportStdout(t, []string{"--db", f.path, "--out", sentinelPath, "--retention", fifoPath})
	assertExitCode(t, runErr, 2)
	if len(stdout) != 0 {
		t.Fatalf("expected zero stdout on FIFO refusal, got %d bytes", len(stdout))
	}
	got, err := os.ReadFile(sentinelPath)
	testutil.FailErr(t, "read sentinel after FIFO refusal", err)
	if !bytes.Equal(sentinel, got) {
		t.Fatalf("pre-existing sentinel modified on FIFO refusal: got %q", got)
	}
}
