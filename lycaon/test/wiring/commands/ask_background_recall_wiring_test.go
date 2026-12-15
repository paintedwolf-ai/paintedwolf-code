package commands_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestAskBackgroundJobOutputThroughRegisteredRecallAndWithheldViewControl(t *testing.T) {
	database := testdbfixture.Open(t, filepath.Join(t.TempDir(), "ask-recall.db"))
	rootDir := t.TempDir()
	const (
		projectID = "proj-ask-recall"
		sessionID = "sess-ask-recall"
	)
	testdbseed.InsertProject(t, database, projectID)
	testdbseed.InsertSession(t, database, sessionID, projectID)

	settled := make(chan bgprocess.Completion, 1)
	var settledOnce sync.Once
	bg := bgprocess.NewRegistry(bgprocess.Config{}, bgprocess.Hooks{
		Complete: func(_ context.Context, completion bgprocess.Completion) {
			settledOnce.Do(func() { settled <- completion })
		},
	})
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })

	handle, err := bg.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID:   sessionID,
		ProjectID:   projectID,
		CommandLine: "ask-bg-job",
		OriginTool:  "command",
		ToolCallID:  "call-ask-bg",
		Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, _ = io.WriteString(stdout, "ask-page-one\n")
			return bgprocess.ProgramJobResult{ExitCode: 0}, nil
		},
	})
	testutil.FailErr(t, "start program", err)

	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case comp := <-settled:
		if comp.Handle != handle {
			t.Fatalf("settled handle = %q, want %q", comp.Handle, handle)
		}
	case <-waitCtx.Done():
		t.Fatalf("timed out waiting for job %q publication and settlement: %v", handle, waitCtx.Err())
	}

	svc := recall.NewService(database, rootDir)
	testutil.FailErr(t, "bind job.output", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		JobOutput: (&command.CommandOutputTool{Registry: bg}).Run,
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	var gateCalls int
	svc.SetRecordOperationGate(func(_ context.Context, caller recall.Caller, view, op string, params map[string]any) error {
		gateCalls++
		if view != "job.output" || op != "command_output" || caller.SessionID != sessionID || params["handle"] != handle {
			return fmt.Errorf("unexpected recall gate call: session=%q view=%q op=%q handle=%v", caller.SessionID, view, op, params["handle"])
		}
		return nil
	})
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, svc))

	baseCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: projectID},
		Source:   tools.InvocationSource{AskMode: true, ReadOnly: true},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: []string{"recall"},
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
	}

	t.Run("authorized_cursor_zero_decodes_record_envelope", func(t *testing.T) {
		tc := baseCtx
		tc.Turn.RecallViewGrants = map[string]bool{"job.output": true}
		raw, err := reg.Run(t.Context(), "recall", map[string]any{
			"record": map[string]any{
				"view": "job.output",
				"params": map[string]any{
					"handle": handle,
					"cursor": int64(0),
				},
			},
		}, tc)
		testutil.FailErr(t, "run recall job.output", err)
		var env recall.Result
		testutil.FailErr(t, "decode recall result", json.Unmarshal([]byte(raw), &env))
		if env.Record == nil || env.Record.View != "job.output" {
			t.Fatalf("record = %+v, want view job.output", env.Record)
		}
		payload, err := json.Marshal(env.Record.Data)
		testutil.FailErr(t, "marshal record data", err)
		if !strings.Contains(string(payload), "ask-page-one") {
			t.Fatalf("record payload missing ask-page-one: %s", payload)
		}
		if gateCalls != 1 {
			t.Fatalf("gate calls = %d, want 1", gateCalls)
		}
	})

	t.Run("missing_cursor_rejected", func(t *testing.T) {
		tc := baseCtx
		tc.Turn.RecallViewGrants = map[string]bool{"job.output": true}
		_, err := reg.Run(t.Context(), "recall", map[string]any{
			"record": map[string]any{
				"view": "job.output",
				"params": map[string]any{
					"handle": handle,
				},
			},
		}, tc)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != "RECALL_RECORD_INVALID" {
			t.Fatalf("missing cursor err = %v, want ToolReject RECALL_RECORD_INVALID", err)
		}
	})

	t.Run("withheld_job_output_view_denied", func(t *testing.T) {
		tc := baseCtx
		tc.Turn.RecallViewGrants = map[string]bool{}
		tc.Turn.RecallViewDenies = map[string]bool{"job.output": true}
		_, err := reg.Run(t.Context(), "recall", map[string]any{
			"record": map[string]any{
				"view": "job.output",
				"params": map[string]any{
					"handle": handle,
					"cursor": int64(0),
				},
			},
		}, tc)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
			t.Fatalf("withheld view err = %v, want ToolReject RECALL_SCOPE_NOT_PERMITTED", err)
		}
	})
}
