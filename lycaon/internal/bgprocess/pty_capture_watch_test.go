package bgprocess

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRunPTYCaptureStopsProcessWhenTimeoutSnapshotFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	reg := newTestRegistry(t, DefaultConfig(), Hooks{})
	// Leave capture projector nil so SnapshotPTY fails after timeout.
	reg.Output.SetCaptureProjector(nil)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := filepath.Join(dir, "hold.sh")
	body := "#!/bin/sh\necho $$ > " + pidFile + "\nexec sleep 30\n"
	testutil.FailErr(t, "write hold.sh", os.WriteFile(script, []byte(body), 0o755))

	_, err := reg.Terminal.runPTYCapture(t.Context(), "s1", "", "p1", hostcmd.Request{
		Launch:     lycexec.HostLaunch("sealed pty timeout cleanup test"),
		ProjectDir: dir,
		Stages:     []lycexec.Stage{{Name: script}},
	}, hostcmd.NewRunner(), lycexec.WinSize{Cols: 80, Rows: 24}, confine.SpawnFacts{}, 200*time.Millisecond)
	if err == nil {
		t.Fatal("expected snapshot error when projector is nil")
	}
	rawPID, readErr := os.ReadFile(pidFile)
	testutil.FailErr(t, "read child pid", readErr)
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	testutil.FailErr(t, "parse child pid", convErr)
	if osprocess.Alive(pid) {
		if p, findErr := os.FindProcess(pid); findErr == nil {
			_ = p.Kill()
		}
		t.Fatalf("child process %d still alive after timed-out RunPTYCapture snapshot failure", pid)
	}
}

func TestInspectProcessOutputUsesRawByteEndAcrossRedactions(t *testing.T) {
	cases := []struct {
		name   string
		secret string
	}{
		{name: "longer replacement", secret: "short-sec"},
		{name: "shorter replacement", secret: strings.Repeat("S", 100)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newProjectionHarness(t, DefaultRingBufferBytes)
			matcher := &secretmatch.Matcher{}
			matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
				return []secretmatch.HarvestedValue{{
					Secret:         tc.secret,
					RuleID:         secretmatch.ManagedRuleID,
					Title:          secretmatch.ManagedRuleTitle,
					Source:         secretmatch.SourceRememberedMatch,
					NonDisclosable: true,
					Reference:      commandEchoReference,
				}}
			})
			h.reg.Output.SetCaptureProjector(captureprojection.New(matcher, nil))

			h.write("stdout", tc.secret)
			firstEnd := int64(len(tc.secret))
			state1, err := h.reg.Output.InspectProcessOutput(t.Context(), "s1", "h1", 0)
			testutil.FailErr(t, "first inspect", err)
			if !state1.HasProcessBytes || state1.ProcessEndCursor != firstEnd {
				t.Fatalf("first inspect = %+v, want HasProcessBytes=true ProcessEndCursor=%d", state1, firstEnd)
			}

			// A short write following the redacted chunk must advance from firstEnd.
			h.write("stdout", "ok\n")
			secondEnd := firstEnd + 3
			state2, err := h.reg.Output.InspectProcessOutput(t.Context(), "s1", "h1", state1.ProcessEndCursor)
			testutil.FailErr(t, "second inspect", err)
			if !state2.HasProcessBytes || state2.ProcessEndCursor != secondEnd {
				t.Fatalf("second inspect = %+v, want HasProcessBytes=true ProcessEndCursor=%d", state2, secondEnd)
			}
		})
	}
}

func TestReadPTYExactLimitIsNotTruncated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	cases := []struct {
		size      int
		truncated bool
	}{
		{size: 1023, truncated: false},
		{size: 1024, truncated: false},
		{size: 1025, truncated: true},
	}
	for _, tc := range cases {
		t.Run(strconv.Itoa(tc.size), func(t *testing.T) {
			reg := newTestRegistry(t, DefaultConfig(), Hooks{})
			dir := t.TempDir()
			payload := strings.Repeat("a", tc.size)
			payloadFile := filepath.Join(dir, "payload.txt")
			testutil.FailErr(t, "write payload", os.WriteFile(payloadFile, []byte(payload), 0o644))

			handle, err := reg.Terminal.StartPTY(t.Context(), "s1", "", "p1", hostcmd.Request{
				Launch:     lycexec.HostLaunch("read pty exact limit test"),
				ProjectDir: dir,
				Stages:     []lycexec.Stage{{Name: "cat", Args: []string{payloadFile}}},
			}, hostcmd.NewRunner(), lycexec.WinSize{Cols: 80, Rows: 24}, confine.SpawnFacts{})
			testutil.FailErr(t, "StartPTY", err)
			defer func() { _, _ = reg.Terminal.ClosePTY("s1", handle) }()

			finished, err := reg.Lifecycle.Await(t.Context(), "s1", handle, 5*time.Second)
			testutil.FailErr(t, "Await", err)
			if !finished {
				t.Fatal("cat did not exit")
			}

			res, err := reg.Terminal.ReadPTY(t.Context(), "s1", handle, PTYReadOpts{
				Idle: 50 * time.Millisecond, Timeout: 2 * time.Second, MaxBytes: 1024,
			})
			testutil.FailErr(t, "ReadPTY", err)
			wantLen := min(tc.size, 1024)
			if res.BytesReturned != wantLen {
				t.Fatalf("BytesReturned = %d, want %d", res.BytesReturned, wantLen)
			}
			if res.Truncated != tc.truncated || res.PageContinuation != tc.truncated {
				t.Fatalf("size=%d: Truncated=%v PageContinuation=%v, want %v", tc.size, res.Truncated, res.PageContinuation, tc.truncated)
			}
		})
	}
}

func TestInspectProcessOutputUsesScreenedWindowNotSecondReadSince(t *testing.T) {
	h := newProjectionHarness(t, 16)
	first, second := "process output", " beyond capacity"
	kept := int64(len(first))
	end := kept + int64(len(second))
	h.write("stdout", first)
	h.write("stdout", second)

	// A writer can append while screening holds publishMu. Only its later
	// publication must wait. Force that interleaving without a timing race.
	appendHost := sync.OnceFunc(func() {
		h.proc.buffer.AppendWithOrigin("stderr", []byte("H"), true)
	})
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		appendHost()
		return nil
	})
	h.reg.Output.SetCaptureProjector(captureprojection.New(matcher, nil))

	state, err := h.reg.Output.InspectProcessOutput(t.Context(), "s1", "h1", 0)
	testutil.FailErr(t, "inspect during eviction", err)
	if head := h.proc.buffer.Head(); head != kept {
		t.Fatalf("retained head = %d, want %d after eviction", head, kept)
	}
	if state.Head != 0 || state.NextCursor != end || !state.HasProcessBytes || state.ProcessEndCursor != end {
		t.Fatalf("first inspection = %+v, want process bytes [0, %d)", state, end)
	}
	next, err := h.reg.Output.InspectProcessOutput(t.Context(), "s1", "h1", end)
	testutil.FailErr(t, "inspect after eviction", err)
	if next.Head != kept || next.NextCursor != end+1 || next.HasProcessBytes {
		t.Fatalf("next inspection = %+v, want only the host byte at %d", next, end)
	}
}
