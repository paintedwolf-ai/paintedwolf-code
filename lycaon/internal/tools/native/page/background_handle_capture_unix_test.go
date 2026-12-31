//go:build unix

package page_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// jobHandoff hands every background job to the caller under its own handle.
type jobHandoff struct{}

func (jobHandoff) HandoffCommand(_ context.Context, _ tools.ToolContext, handle string, cursor int64) (command.DerivedCommandHandoff, bool, error) {
	return command.DerivedCommandHandoff{Handle: handle, OutputCursor: cursor}, true, nil
}

func (jobHandoff) HandoffBound(handle string, cursor int64) command.DerivedCommandHandoff {
	return command.DerivedCommandHandoff{Handle: handle, OutputCursor: cursor}
}

func (jobHandoff) ReconcileShellJoin(context.Context, tools.ToolContext, string) error { return nil }

func TestDocumentedBackgroundCommandYieldsHandleAcceptedByCapturePage(t *testing.T) {
	schemasDir := filepath.Join("..", "..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas")
	cfg, err := toolschema.LoadSchemaDir(schemasDir)
	testutil.FailErr(t, "load tool schemas", err)

	cmdMeta, ok := cfg.Tools["command"]
	if !ok {
		t.Fatal("command schema missing")
	}
	if err := tools.ValidateToolArgs(cmdMeta.Schema, map[string]any{
		"command":    "external -- /bin/sh -c 'sleep 5'",
		"background": true,
	}); err == nil {
		t.Fatal("expected command schema to reject unknown background field")
	}

	bgCmd := "external -- /bin/sh -c 'sleep 5' &"
	if err := tools.ValidateToolArgs(cmdMeta.Schema, map[string]any{
		"command": bgCmd,
	}); err != nil {
		testutil.FailErr(t, "command schema rejected documented trailing-& call", err)
	}

	f := programtest.New(t, programtest.Options{})
	f.Runtime.SetDerivedWatches(jobHandoff{})
	raw, err := f.Call(t, t.Context(), bgCmd)
	testutil.FailErr(t, "launch documented background command", err)
	var outcome struct {
		BackgroundJobs []struct {
			Handle string `json:"handle"`
		} `json:"background_jobs"`
	}
	testutil.FailErr(t, "decode command result", json.Unmarshal([]byte(raw), &outcome))
	jobs := f.Background.LedgerJobs(f.Session)
	if len(jobs) != 1 {
		t.Fatalf("expected one & job, ledger %+v", jobs)
	}
	handle := jobs[0].Handle
	t.Cleanup(func() {
		_, _ = f.Background.Lifecycle.Stop(f.Session, handle, bgprocess.TerminationStoppedByAgent)
	})
	// The agent only knows the handle its result names.
	if len(outcome.BackgroundJobs) != 1 || outcome.BackgroundJobs[0].Handle != handle {
		t.Fatalf("command result background_jobs = %+v, want the running job %q", outcome.BackgroundJobs, handle)
	}

	captureMeta, ok := cfg.Tools["capture_page"]
	if !ok {
		t.Fatal("capture_page schema missing")
	}
	captureArgs := map[string]any{
		"url":            "http://127.0.0.1:18080/",
		"process_handle": handle,
	}
	if err := tools.ValidateToolArgs(captureMeta.Schema, captureArgs); err != nil {
		testutil.FailErr(t, "capture_page schema rejected background handle", err)
	}

	// Without a browser pool the call ends at the pool, after every check of the
	// call itself: a running handle must get that far.
	handler := page.CaptureHandler(nil, f.Background, nil)
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: f.Session}}
	tctx.Local.LoopbackConnectGranted, tctx.Local.LoopbackConnectPorts = true, []uint16{18080}
	_, err = handler(t.Context(), captureArgs, tctx)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.BrowserUnavailable || reject.Data["reason"] != "nil_pool" {
		t.Fatalf("capture_page with live background handle %q = %v, want it to reach the missing browser pool", handle, err)
	}

	// After stopping the background job and waiting for it to exit,
	// the same capture_page call must reject with CaptureProcessNotRunning.
	exited := make(chan struct{})
	f.Background.Lifecycle.OnExit(f.Session, handle, func() { close(exited) })
	_, stopErr := f.Background.Lifecycle.Stop(f.Session, handle, bgprocess.TerminationStoppedByAgent)
	testutil.FailErr(t, "stop background command", stopErr)
	select {
	case <-exited:
	case <-t.Context().Done():
		t.Fatalf("background command %q did not exit after stop: %v", handle, t.Context().Err())
	}
	_, err = handler(t.Context(), captureArgs, tctx)
	reject = nil
	if !errors.As(err, &reject) || reject.Code != policycode.CaptureProcessNotRunning {
		t.Fatalf("capture_page after stop = %v, want %s", err, policycode.CaptureProcessNotRunning)
	}
}
