//go:build unix

package page_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

	for _, name := range []string{"capture_page.yaml", "measure_page.yaml", "page_open.yaml"} {
		raw, readErr := os.ReadFile(filepath.Join(schemasDir, name))
		testutil.FailErr(t, "read schema "+name, readErr)
		if strings.Contains(string(raw), "background:true") {
			t.Fatalf("%s still instructs unsupported command background:true", name)
		}
	}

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
}

func TestHeldStopDocsNameHeldResultNotCallResult(t *testing.T) {
	platformDir := filepath.Join("..", "..", "..", "..", "config", "packs", "painted-wolf", "platform")
	heldStopRaw, err := os.ReadFile(filepath.Join(platformDir, "tools", "schemas", "held_stop.yaml"))
	testutil.FailErr(t, "read held_stop.yaml", err)
	if strings.Contains(string(heldStopRaw), "call_result") || !strings.Contains(string(heldStopRaw), "held_result") {
		t.Fatalf("held_stop.yaml must name held_result, not call_result:\n%s", string(heldStopRaw))
	}

	releaseRaw, err := os.ReadFile(filepath.Join(platformDir, "host", "decision-release.json"))
	testutil.FailErr(t, "read decision-release.json", err)
	var release struct {
		Preload struct {
			Options map[string]string `json:"options"`
		} `json:"preload"`
	}
	testutil.FailErr(t, "unmarshal decision-release.json", json.Unmarshal(releaseRaw, &release))
	desc := release.Preload.Options["held_stop"]
	if strings.Contains(desc, "call_result") || !strings.Contains(desc, "held_result") {
		t.Fatalf("decision-release.json held_stop option = %q, want held_result and no call_result", desc)
	}
}
