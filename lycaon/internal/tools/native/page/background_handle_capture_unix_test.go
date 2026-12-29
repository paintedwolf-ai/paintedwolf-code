//go:build unix

package page_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/page"
	"github.com/lycaon/lycaon/internal/toolschema"
)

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
	_, err = f.Call(t, t.Context(), bgCmd)
	testutil.FailErr(t, "launch documented background command", err)
	jobs := f.Background.LedgerJobs(f.Session)
	if len(jobs) != 1 {
		t.Fatalf("expected one & job, ledger %+v", jobs)
	}
	handle := jobs[0].Handle
	t.Cleanup(func() {
		_, _ = f.Background.Lifecycle.Stop(f.Session, handle, bgprocess.TerminationStoppedByAgent)
	})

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

	// CaptureHandler with nil pool still runs argument validation and requireCaptureProcess
	// before reaching the browser pool. A running handle must pass requireCaptureProcess.
	handler := page.CaptureHandler(nil, f.Background, nil)
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: f.Session}}
	_, err = handler(t.Context(), captureArgs, tctx)
	var reject *toolrejection.ToolReject
	if errors.As(err, &reject) && (reject.Code == policycode.CaptureProcessNotRunning || reject.Code == policycode.CaptureTargetInvalid) {
		t.Fatalf("capture_page rejected live background handle %q: %v", handle, reject)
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
