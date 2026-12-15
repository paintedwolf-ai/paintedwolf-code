package commands_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/recall"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRecallJobOutputTrustedProgramProvenanceObservationAndWorkerLinkage(t *testing.T) {
	jobDone := make(chan struct{})
	failDone := make(chan struct{})
	f := programtest.New(t, programtest.Options{
		Natives: func(string) map[string]command.NativeOperation {
			return map[string]command.NativeOperation{
				"head": {
					Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, _ commandprogram.OperationRequest) (command.NativePrepared, error) {
						return command.NativePrepared{
							Invoke: func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
								defer close(jobDone)
								_, _ = io.WriteString(streams.Output, "src/unseen.go:42: invented source\ndelivered-from-job\n")
								return toolcontract.ProducerResult{
									Terminal:            toolcontract.ProducerCompleted,
									Complete:            true,
									PublicationEligible: true,
									EffectCertainty:     toolcontract.NoEffect,
								}, nil
							},
						}, nil
					},
				},
				"tail": {
					Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, _ commandprogram.OperationRequest) (command.NativePrepared, error) {
						return command.NativePrepared{
							Invoke: func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
								defer close(failDone)
								_, _ = io.WriteString(streams.Error, "boom\n")
								return toolcontract.ProducerResult{
									Status:          2,
									Terminal:        toolcontract.ProducerFailed,
									StopCode:        "JOB_FAILED_NONZERO",
									EffectCertainty: toolcontract.NoEffect,
								}, errors.New("exit status 2")
							},
						}, nil
					},
				},
			}
		},
	})

	var launchReceiptID string
	f.Configure = func(tc *tools.ToolContext) {
		if launchReceiptID == "" {
			launchReceiptID = tc.Invocation.ID
		}
	}
	launchRaw, err := f.Call(t, t.Context(), "head &")
	testutil.FailErr(t, "launch background program", err)
	if launchReceiptID == "" {
		t.Fatal("launch receipt ID was not recorded")
	}

	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-jobDone:
	case <-waitCtx.Done():
		t.Fatalf("timed out waiting for launched background job: %v", waitCtx.Err())
	}

	var launchProgramID string
	testutil.FailErr(t, "query launched program id",
		f.Database.QueryRowContext(t.Context(), `SELECT id FROM invocation_programs WHERE parent_receipt_id = ?`, launchReceiptID).Scan(&launchProgramID),
	)
	if launchProgramID == "" {
		t.Fatalf("no invocation_programs row for launch receipt %q", launchReceiptID)
	}

	handle := findLatestJobHandle(t, f.Background, f.Session, launchReceiptID, launchRaw)
	awaitJobSettled(t, f.Background, f.Session, handle)

	svc := recall.NewService(f.Database, f.Dir)
	testutil.FailErr(t, "bind job.output", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		JobOutput: (&command.CommandOutputTool{Registry: f.Background}).Run,
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(_ context.Context, caller recall.Caller, view, op string, _ map[string]any) error {
		if view != "job.output" || op != "command_output" || caller.SessionID != f.Session {
			return fmt.Errorf("unexpected gate call: session=%q view=%q op=%q", caller.SessionID, view, op)
		}
		return nil
	})
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, svc))

	st := sessionstore.NewSQL(f.Database)

	// Record a launch-only delivered source bound to launchReceiptID (matching
	// program_output_sources.go:115,227). A later reader must NOT inherit all
	// parent launch evidence merely by reading job.output.
	launchOnlyBytes := []byte("launch-only source\n")
	launchSum := sha256.Sum256(launchOnlyBytes)
	launchPin := toolcontract.SourcePin{
		SourceID:       "source:launch-only",
		Revision:       "rev:1",
		Representation: toolcontract.UTF8SourceBytes,
		SHA256:         hex.EncodeToString(launchSum[:]),
		EndByte:        int64(len(launchOnlyBytes)),
	}
	launchMapping := toolcontract.StreamSourceMapping{
		Source:          launchPin,
		SourceStartByte: 0,
		SourceEndByte:   int64(len(launchOnlyBytes)),
		OutputEndByte:   int64(len(launchOnlyBytes)),
	}
	launchOnlyObs, err := evidence.ConfirmDeliveredSource("launch_only.go", launchPin, launchOnlyBytes, launchOnlyBytes, launchMapping, launchReceiptID, "delivery:launch")
	testutil.FailErr(t, "confirm launch-only source", err)
	launchOnlyHandle, err := st.Evidence.CommitDeliveredSource(t.Context(), f.Session, launchOnlyObs)
	testutil.FailErr(t, "commit launch-only source", err)

	// Fresh invocation and fresh ToolInvocationOut for the registered recall(job.output) read.
	var readReceiptID, readToolCallID string
	readOut := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) {
		readReceiptID = tc.Invocation.ID
		readToolCallID = tc.Identity.ToolCallID
		tc.Effects.Out = readOut
		tc.Turn.TurnOfferedToolNames = []string{"recall"}
		tc.Turn.RecallViewGrants = map[string]bool{"job.output": true}
		tc.Turn.TurnRootCount = 1
		tc.Turn.TurnRootCountKnown = true
	}
	readArgs := map[string]any{
		"record": map[string]any{
			"view": "job.output",
			"params": map[string]any{
				"handle": handle,
				"cursor": int64(0),
			},
		},
	}
	readRaw, err := f.Invoke(t, t.Context(), "recall", readArgs, func(ctx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
		return reg.Run(ctx, "recall", callArgs, tc)
	})
	testutil.FailErr(t, "run registered recall(job.output)", err)
	if readReceiptID == "" || readReceiptID == launchReceiptID {
		t.Fatalf("readReceiptID = %q, launchReceiptID = %q; want distinct non-empty read invocation ID", readReceiptID, launchReceiptID)
	}
	if !strings.Contains(readRaw, "delivered-from-job") {
		t.Fatalf("recall(job.output) output missing delivered-from-job: %s", readRaw)
	}
	if readOut.CommandProgram == nil {
		t.Fatal("fresh recall(job.output) Effects.Out.CommandProgram = nil, want host-propagated program receipt")
	}
	if readOut.CommandProgram.ID != launchProgramID {
		t.Fatalf("CommandProgram.ID = %q, want launch program ID %q", readOut.CommandProgram.ID, launchProgramID)
	}
	if readOut.CommandProgram.ParentReceiptID != launchReceiptID {
		t.Fatalf("CommandProgram.ParentReceiptID = %q, want launch parent receipt ID %q", readOut.CommandProgram.ParentReceiptID, launchReceiptID)
	}
	if readOut.CommandProgram.State != "completed" || readOut.CommandProgram.StatusCode == nil || *readOut.CommandProgram.StatusCode != 0 {
		t.Fatalf("CommandProgram state/status = %+v, want completed/0", readOut.CommandProgram)
	}
	if len(readOut.SourceReads) != 0 {
		t.Fatalf("opaque job.output read must not infer source reads, got %+v", readOut.SourceReads)
	}

	// CommitProgramObservation records an opaque command observation and no spurious source access.
	obsHandle, err := st.Evidence.CommitProgramObservation(t.Context(), f.Session, "recall", readOut.CommandProgram, readRaw)
	testutil.FailErr(t, "CommitProgramObservation", err)
	if obsHandle == "" {
		t.Fatal("CommitProgramObservation returned empty handle for valid recall(job.output) receipt")
	}
	ledger, err := st.Evidence.LoadLedger(t.Context(), f.Session)
	testutil.FailErr(t, "load session evidence ledger", err)
	obsRec, ok := evidence.ResolveHandle(ledger, obsHandle)
	if !ok || obsRec.Kind != "command" || obsRec.SourceTool != "recall" || obsRec.Fidelity != evidence.FidelityOpaque {
		t.Fatalf("expected opaque command observation handle %q, got ok=%t rec=%+v", obsHandle, ok, obsRec)
	}
	for _, rec := range ledger.Handles {
		if rec.Path == "src/unseen.go" {
			t.Fatalf("spurious source access inferred from opaque output: %+v", rec)
		}
	}

	// Worker closeout on the actual recall(job.output) tool result message:
	// retains the opaque command observation tagged on the message and EXCLUDES
	// launch-only delivered source records bound to launchReceiptID.
	recallMsg := api.Message{
		ID:              "msg-recall-read",
		Role:            api.MessageRoleTool,
		Origin:          api.MessageOriginTool,
		Content:         readRaw,
		EvidenceHandles: []string{obsHandle},
		ToolResult: &api.ToolResult{
			Tool:       "recall",
			ToolCallID: readToolCallID,
			Content:    readRaw,
			Invocation: &api.InvocationReceipt{
				ID:         readReceiptID,
				Tool:       "recall",
				ToolCallID: readToolCallID,
				Invoked:    true,
			},
			CommandProgram: readOut.CommandProgram,
		},
	}
	workerLedger, err := workercloseout.LedgerForMessages(st.Evidence, []api.Message{recallMsg}).LoadLedger(t.Context(), f.Session)
	testutil.FailErr(t, "load worker ledger for recall(job.output)", err)
	if _, hasObs := evidence.ResolveHandle(workerLedger, obsHandle); !hasObs {
		t.Fatalf("worker ledger missing opaque command observation %q", obsHandle)
	}
	if _, leakedLaunch := evidence.ResolveHandle(workerLedger, launchOnlyHandle); leakedLaunch {
		t.Fatalf("worker ledger for reader message leaked launch-only evidence %q (launchReceiptID=%q)", launchOnlyHandle, launchReceiptID)
	}

	t.Run("non_success_program_preserves_failed_state_status_and_stop_code", func(t *testing.T) {
		var failLaunchReceiptID string
		f.Configure = func(tc *tools.ToolContext) {
			if failLaunchReceiptID == "" {
				failLaunchReceiptID = tc.Invocation.ID
			}
		}
		failLaunchRaw, err := f.Call(t, t.Context(), "tail &")
		testutil.FailErr(t, "launch failing background program", err)
		select {
		case <-failDone:
		case <-waitCtx.Done():
			t.Fatalf("timed out waiting for failing job: %v", waitCtx.Err())
		}
		var failProgramID string
		testutil.FailErr(t, "query failing program id",
			f.Database.QueryRowContext(t.Context(), `SELECT id FROM invocation_programs WHERE parent_receipt_id = ?`, failLaunchReceiptID).Scan(&failProgramID),
		)
		var failHandle string
		for _, snap := range f.Background.LedgerJobs(f.Session) {
			if snap.Handle != handle {
				failHandle = snap.Handle
			}
		}
		if failHandle == "" {
			t.Fatalf("failed job handle not found (raw=%s)", failLaunchRaw)
		}
		awaitJobSettled(t, f.Background, f.Session, failHandle)

		failOut := &tools.ToolInvocationOut{}
		f.Configure = func(tc *tools.ToolContext) {
			tc.Effects.Out = failOut
			tc.Turn.TurnOfferedToolNames = []string{"recall"}
			tc.Turn.RecallViewGrants = map[string]bool{"job.output": true}
			tc.Turn.TurnRootCount = 1
			tc.Turn.TurnRootCountKnown = true
		}
		_, err = f.Invoke(t, t.Context(), "recall", map[string]any{
			"record": map[string]any{
				"view":   "job.output",
				"params": map[string]any{"handle": failHandle, "cursor": int64(0)},
			},
		}, func(ctx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
			return reg.Run(ctx, "recall", callArgs, tc)
		})
		testutil.FailErr(t, "read failing job via recall(job.output)", err)
		if failOut.CommandProgram == nil {
			t.Fatal("failing job read did not propagate CommandProgram")
		}
		if failOut.CommandProgram.ID != failProgramID || failOut.CommandProgram.ParentReceiptID != failLaunchReceiptID {
			t.Fatalf("failing CommandProgram identity = %+v, want ID=%q ParentReceiptID=%q", failOut.CommandProgram, failProgramID, failLaunchReceiptID)
		}
		if failOut.CommandProgram.State != "failed" || failOut.CommandProgram.StatusCode == nil || *failOut.CommandProgram.StatusCode != 2 {
			t.Fatalf("failing CommandProgram state/status = %+v, want failed/2", failOut.CommandProgram)
		}
	})

	t.Run("absent_provenance_fails_closed", func(t *testing.T) {
		rawDone := make(chan struct{})
		rawHandle, err := f.Background.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
			SessionID:   f.Session,
			ProjectID:   "proj-raw",
			CommandLine: "raw-no-provenance",
			OriginTool:  "command",
			ToolCallID:  "call-raw",
			Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
				defer close(rawDone)
				_, _ = io.WriteString(stdout, "raw-output-only\n")
				return bgprocess.ProgramJobResult{ExitCode: 0}, nil
			},
		})
		testutil.FailErr(t, "start raw job", err)
		<-rawDone

		rawOut := &tools.ToolInvocationOut{}
		f.Configure = func(tc *tools.ToolContext) {
			tc.Effects.Out = rawOut
			tc.Turn.TurnOfferedToolNames = []string{"recall"}
			tc.Turn.RecallViewGrants = map[string]bool{"job.output": true}
			tc.Turn.TurnRootCount = 1
			tc.Turn.TurnRootCountKnown = true
		}
		outStr, err := f.Invoke(t, t.Context(), "recall", map[string]any{
			"record": map[string]any{
				"view":   "job.output",
				"params": map[string]any{"handle": rawHandle, "cursor": int64(0)},
			},
		}, func(ctx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
			return reg.Run(ctx, "recall", callArgs, tc)
		})
		testutil.FailErr(t, "read raw job", err)
		if rawOut.CommandProgram != nil {
			t.Fatalf("job without host provenance unexpectedly populated CommandProgram: %+v", rawOut.CommandProgram)
		}
		obs, err := st.Evidence.CommitProgramObservation(t.Context(), f.Session, "recall", rawOut.CommandProgram, outStr)
		testutil.FailErr(t, "CommitProgramObservation nil", err)
		if obs != "" {
			t.Fatalf("expected empty observation handle for nil CommandProgram, got %q", obs)
		}
	})

	t.Run("unrelated_recall_and_withheld_view_fail_closed", func(t *testing.T) {
		queryOut := &tools.ToolInvocationOut{}
		f.Configure = func(tc *tools.ToolContext) {
			tc.Effects.Out = queryOut
			tc.Turn.TurnOfferedToolNames = []string{"recall"}
			tc.Turn.RecallViewGrants = map[string]bool{"job.output": true}
			tc.Turn.TurnRootCount = 1
			tc.Turn.TurnRootCountKnown = true
		}
		queryRaw, err := f.Invoke(t, t.Context(), "recall", map[string]any{"query": "delivered-from-job"}, func(ctx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
			return reg.Run(ctx, "recall", callArgs, tc)
		})
		testutil.FailErr(t, "unrelated recall query", err)
		if queryOut.CommandProgram != nil {
			t.Fatalf("unrelated recall query unexpectedly set CommandProgram: %+v (raw=%s)", queryOut.CommandProgram, queryRaw)
		}

		withheldOut := &tools.ToolInvocationOut{}
		f.Configure = func(tc *tools.ToolContext) {
			tc.Effects.Out = withheldOut
			tc.Turn.TurnOfferedToolNames = []string{"recall"}
			tc.Turn.RecallViewGrants = map[string]bool{}
			tc.Turn.RecallViewDenies = map[string]bool{"job.output": true}
			tc.Turn.TurnRootCount = 1
			tc.Turn.TurnRootCountKnown = true
		}
		_, err = f.Invoke(t, t.Context(), "recall", readArgs, func(ctx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
			return reg.Run(ctx, "recall", callArgs, tc)
		})
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
			t.Fatalf("withheld job.output err = %v, want RECALL_SCOPE_NOT_PERMITTED", err)
		}
		if withheldOut.CommandProgram != nil {
			t.Fatalf("withheld job.output unexpectedly set CommandProgram: %+v", withheldOut.CommandProgram)
		}
	})

	t.Run("historical_command_output_replay_preserved", func(t *testing.T) {
		var env recall.Result
		testutil.FailErr(t, "decode recall result", json.Unmarshal([]byte(readRaw), &env))
		legacyMsg := api.Message{
			ID:              "msg-legacy-replay",
			Role:            api.MessageRoleTool,
			Origin:          api.MessageOriginTool,
			Content:         readRaw,
			EvidenceHandles: []string{obsHandle},
			ToolResult: &api.ToolResult{
				Tool:       "command_output",
				ToolCallID: "call-legacy",
				Content:    readRaw,
				Invocation: &api.InvocationReceipt{
					ID:         readReceiptID,
					Tool:       "command_output",
					ToolCallID: "call-legacy",
					Invoked:    true,
				},
				CommandProgram: readOut.CommandProgram,
			},
		}
		legacyLedger, err := workercloseout.LedgerForMessages(st.Evidence, []api.Message{legacyMsg}).LoadLedger(t.Context(), f.Session)
		testutil.FailErr(t, "load worker ledger for historical command_output", err)
		if _, found := evidence.ResolveHandle(legacyLedger, obsHandle); !found {
			t.Fatalf("historical command_output replay lost observation %q", obsHandle)
		}
		if _, leakedLaunch := evidence.ResolveHandle(legacyLedger, launchOnlyHandle); leakedLaunch {
			t.Fatalf("historical command_output replay unexpectedly leaked launch-only record %q", launchOnlyHandle)
		}
	})
}

func findLatestJobHandle(t *testing.T, bg *bgprocess.Registry, sessionID, launchReceiptID, launchRaw string) string {
	t.Helper()
	for _, snap := range bg.ActiveJobs(sessionID) {
		return snap.Handle
	}
	for _, snap := range bg.LedgerJobs(sessionID) {
		return snap.Handle
	}
	t.Fatalf("no background job handle recorded after launch %q (raw=%s)", launchReceiptID, launchRaw)
	return ""
}

func awaitJobSettled(t *testing.T, bg *bgprocess.Registry, sessionID, handle string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, running := bg.State(sessionID, handle)
		if !running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for job %q to settle", handle)
}
