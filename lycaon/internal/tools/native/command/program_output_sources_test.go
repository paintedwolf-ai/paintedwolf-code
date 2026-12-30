package command

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestOptionalSourceCaptureAdmitsAndReleasesMemory(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "file"), []byte("source\n"), 0600))
	for _, limit := range []int64{1024, 1 << 20} {
		memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: limit, State: 1 << 20})
		testutil.FailErr(t, "memory owner", err)
		run := &programRun{memory: memory, tc: tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}}}}
		pin := toolcontract.SourcePin{SourceID: "disk:r1/file", Representation: toolcontract.OriginalEncodedBytes, EndByte: 7}
		path, captured, release, ok := loadCapturedSourceForPin(t.Context(), run, pin, 7)
		if limit == 1024 {
			if ok || captured != nil || release != nil || memory.InUse().Working != 0 {
				t.Fatalf("unadmitted capture=%q %q %v memory=%+v", path, captured, ok, memory.InUse())
			}
			continue
		}
		if !ok || path != "file" || string(captured) != "source\n" || memory.InUse().Working == 0 {
			t.Fatalf("admitted capture=%q %q %v memory=%+v", path, captured, ok, memory.InUse())
		}
		release()
		if memory.InUse().Working != 0 {
			t.Fatalf("capture lease leaked %+v", memory.InUse())
		}
		pin.Representation = toolcontract.LogicalUTF8LF
		testutil.FailErr(t, "seed unsupported text", os.WriteFile(filepath.Join(root, "file"), []byte{0xff}, 0600))
		if _, _, _, ok := loadCapturedSourceForPin(t.Context(), run, pin, 1); ok || memory.InUse().Working != 0 {
			t.Fatal("failed decoding retained capture memory or granted credit")
		}
	}
}

func TestOptionalSourceCaptureReadsWorkerBytes(t *testing.T) {
	root, branch := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "seed project source", os.WriteFile(filepath.Join(root, "file"), []byte("project\n"), 0600))
	testutil.FailErr(t, "seed worker source", os.WriteFile(filepath.Join(branch, "file"), []byte("worker\n"), 0600))
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
	testutil.FailErr(t, "memory owner", err)
	run := &programRun{memory: memory, tc: tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}, WorkerBranchRoot: branch,
	}}}
	pin := toolcontract.SourcePin{SourceID: "disk:worker-branch/file", Representation: toolcontract.OriginalEncodedBytes, EndByte: 7}
	path, captured, release, ok := loadCapturedSourceForPin(t.Context(), run, pin, 7)
	if !ok {
		t.Fatal("worker source capture unavailable")
	}
	release()
	if path != "file" || string(captured) != "worker\n" || memory.InUse().Working != 0 {
		t.Fatalf("worker capture = %q %q, memory = %+v", path, captured, memory.InUse())
	}
}

type noopProgramProvenance struct{}

func (noopProgramProvenance) BeginProgramPublication(context.Context, string, string) error {
	return nil
}

func (noopProgramProvenance) StageProgramPublication(context.Context, evidence.ProgramProvenanceTarget, evidence.ProgramHTTPProvenance) error {
	return nil
}

func (noopProgramProvenance) CommitProgramPublication(context.Context, string, string) error {
	return nil
}

func (noopProgramProvenance) MarkProgramPublicationMaterialized(context.Context, string, string) error {
	return nil
}

func (noopProgramProvenance) ListRecoverableProgramPublications(context.Context, string, int) ([]evidence.ProgramPublicationKey, error) {
	return nil, nil
}

func (noopProgramProvenance) ExternalCustodyForPaths(context.Context, string, string, []string) (evidence.ExternalContent, error) {
	return evidence.ExternalContent{}, nil
}

func TestBeginProgramRedactedSourceClearsSourceExact(t *testing.T) {
	db := testdbfixture.Open(t, "source-redaction.db")
	testdbseed.InsertSession(t, db, "sess-redacted", testdbseed.DefaultProjectID)
	recorder := invocation.NewSQLRecorder(db)
	rawToken := "PW_SYNTH_SECRET_ABCDEF123456"
	matcher := &secretmatch.Matcher{}
	fp, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{7}, 32))
	testutil.FailErr(t, "fingerprinter", err)
	matcher.SetFingerprinter(fp)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Name:           "token",
			Secret:         rawToken,
			RuleID:         secretmatch.ManagedRuleID,
			Title:          secretmatch.ManagedRuleTitle,
			Source:         secretmatch.SourceRememberedMatch,
			NonDisclosable: true,
		}}
	})
	blobs := blobstore.Store{Root: t.TempDir()}
	runtime := &ProgramRuntime{
		Recorder:   recorder,
		Blobs:      blobs,
		Projector:  captureprojection.New(matcher, nil),
		Provenance: noopProgramProvenance{},
	}

	source := "echo " + rawToken
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 64 << 20})
	testutil.FailErr(t, "program memory", err)
	parsed, lease, err := parseProgram(t.Context(), memory, "command", source)
	testutil.FailErr(t, "parse program", err)
	defer func() { _ = parsed.Close() }()
	defer lease.Close()

	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	parentReceipt, err := recorder.Begin(t.Context(), invocation.Start{
		ProjectID:  testdbseed.DefaultProjectID,
		SessionID:  "sess-redacted",
		ToolCallID: "call-redacted",
		ToolName:   "command",
		Args:       map[string]any{"command": source},
		Contract:   contract,
	})
	testutil.FailErr(t, "begin parent invocation", err)

	run := &programRun{
		source:        source,
		memory:        memory,
		parentReceipt: parentReceipt.ID,
		tc:            tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-redacted", ToolCallID: "call-redacted"}},
	}
	run.root.Identity = toolcontract.ExecutionIdentity{
		ProgramID:   "prog-redacted",
		ExecutionID: "exec-root",
	}

	outputs, err := invocation.NewProgramOutputRetention(t.Context(), recorder, blobs, "sess-redacted", runtime.sessionResources("sess-redacted"))
	testutil.FailErr(t, "new program output retention", err)
	testutil.FailErr(t, "restore output retention", outputs.Restore(t.Context()))
	defer func() { _ = outputs.Close(t.Context()) }()

	screening := captureprojection.StreamOptions{
		WorkingMemory: memory,
		Bounds: secretmatch.StreamBounds{
			InputBytes:   invocation.MaximumProgramInputBytes,
			OutputBytes:  invocation.MaximumProgramInputBytes,
			MemoryBytes:  32 << 20,
			DetectorWork: 1 << 30,
		},
	}
	err = runtime.beginProgram(t.Context(), run, outputs, lease.Plan, captureprojection.Scope{SessionID: "sess-redacted"}, screening)
	testutil.FailErr(t, "beginProgram with secret-bearing command source", err)

	var sourceExact int
	err = db.QueryRowContext(t.Context(), `SELECT source_exact FROM invocation_programs WHERE id = ?`, "prog-redacted").Scan(&sourceExact)
	testutil.FailErr(t, "query source_exact", err)
	if sourceExact != 0 {
		t.Fatalf("expected source_exact=0 for redacted command source, got %d", sourceExact)
	}

	var redacted int
	var preview string
	err = db.QueryRowContext(t.Context(), `SELECT redacted, preview FROM invocation_program_outputs WHERE program_id = ? AND stream = 'source'`, "prog-redacted").Scan(&redacted, &preview)
	testutil.FailErr(t, "query source output", err)
	if redacted != 1 {
		t.Fatalf("expected redacted=1 for command source output, got %d", redacted)
	}
	if strings.Contains(preview, rawToken) {
		t.Fatalf("raw secret leaked into durable source preview: %q", preview)
	}
}

func TestReasonForEmittedRecordPinPerSourceAndUnknownOmitted(t *testing.T) {
	pin := tools.EmittedRecordPin{SourceID: "record:messages/m1", Relation: "messages", RecordID: "m1"}

	if got := reasonForEmittedRecordPin(pin, map[string]bool{pin.SourceID: true}, nil); got != "cut" {
		t.Fatalf("inFinal pin = %q want cut", got)
	}
	pinRedirect := pin
	pinRedirect.Sink = tools.RecordSinkRedirected
	if got := reasonForEmittedRecordPin(pinRedirect, nil, nil); got != "cut" {
		t.Fatalf("redirected pin = %q want cut", got)
	}
	pinStdout := pin
	pinStdout.Sink = tools.RecordSinkStdout
	if got := reasonForEmittedRecordPin(pinStdout, nil, nil); got != "cut" {
		t.Fatalf("stdout pin = %q want cut", got)
	}
	pipeA := new(byte)
	pipeB := new(byte)
	pinPiped := pin
	pinPiped.Sink = tools.RecordSinkPiped
	pinPiped.Pipe = pipeA
	// Direct redirection on the pipe stage proves the record was cut.
	edges := map[any]pipeStageDisposition{
		pipeA: {redirected: true},
	}
	if got := reasonForEmittedRecordPin(pinPiped, nil, edges); got != "cut" {
		t.Fatalf("piped redirected pin = %q want cut", got)
	}
	// Multi-stage projection ending in redirection proves the record was cut.
	edges = map[any]pipeStageDisposition{
		pipeA: {nextPipe: pipeB, projected: map[string]bool{pin.SourceID: true}},
		pipeB: {projected: map[string]bool{pin.SourceID: true}, redirected: true},
	}
	if got := reasonForEmittedRecordPin(pinPiped, nil, edges); got != "cut" {
		t.Fatalf("multi-stage projected redirected pin = %q want cut", got)
	}
	// Multi-stage projection reaching top-level stdout without surviving delivery proves cut.
	edges = map[any]pipeStageDisposition{
		pipeA: {projected: map[string]bool{pin.SourceID: true}, topLevel: true},
	}
	if got := reasonForEmittedRecordPin(pinPiped, nil, edges); got != "cut" {
		t.Fatalf("projected top-level pin = %q want cut", got)
	}
	// Stage that did not project this specific sourceID and did not redirect omits unproven reason,
	// even if another record was projected on the same stage.
	edges = map[any]pipeStageDisposition{
		pipeA: {projected: map[string]bool{"record:messages/m0": true}, topLevel: true},
	}
	if got := reasonForEmittedRecordPin(pinPiped, nil, edges); got != "" {
		t.Fatalf("unprojected piped pin with sibling projection = %q want empty", got)
	}
	edges = map[any]pipeStageDisposition{
		pipeA: {topLevel: true},
	}
	if got := reasonForEmittedRecordPin(pinPiped, nil, edges); got != "" {
		t.Fatalf("unprojected piped pin without redirection = %q want empty", got)
	}
	// When cause cannot be established (unknown sink or piped with no settled stage), omit reason.
	if got := reasonForEmittedRecordPin(pin, nil, nil); got != "" {
		t.Fatalf("unknown sink pin = %q want empty", got)
	}
	if got := reasonForEmittedRecordPin(pinPiped, nil, nil); got != "" {
		t.Fatalf("piped pin with no settled stage = %q want empty", got)
	}
}

func TestSettleRecordProvenancePipedThenRedirectedPreservesCut(t *testing.T) {
	out := &tools.ToolInvocationOut{}
	run := &programRun{
		tc: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess-piped-redir"},
			Effects:  tools.InvocationEffects{Out: out},
		},
	}
	pipeA := new(byte)
	out.AddEmittedRecordPin(tools.EmittedRecordPin{
		SourceID:     "record:messages/m1",
		Relation:     "messages",
		EvidenceKind: "recall",
		RecordID:     "m1",
		Sink:         tools.RecordSinkPiped,
		Pipe:         pipeA,
	})
	out.AddEmittedRecordPin(tools.EmittedRecordPin{
		SourceID:     "record:messages/m1",
		Relation:     "messages",
		EvidenceKind: "recall",
		RecordID:     "m1",
		Sink:         tools.RecordSinkRedirected,
	})

	settleRecordProvenance(run, nil, map[string]bool{})
	if len(out.RecordDeliveries.Uncredited) != 1 ||
		out.RecordDeliveries.Uncredited[0].RecordID != "m1" ||
		out.RecordDeliveries.Uncredited[0].Reason != "cut" {
		t.Fatalf("uncredited = %+v, want one cut entry for m1", out.RecordDeliveries.Uncredited)
	}
}

type stubRecordSourceObserver struct {
	ref string
}

func (s stubRecordSourceObserver) CommitDeliveredSource(context.Context, string, evidence.DeliveredSourceObservation) (string, error) {
	return s.ref, nil
}

func TestCommitRecordDeliveryCreditsWhenOwnerAcknowledgesDespiteReceiptFailure(t *testing.T) {
	db := testdbfixture.Open(t, "record-delivery-receipt-fail.db")
	const sessionID = "sess-record-receipt-fail"
	testdbseed.InsertSession(t, db, sessionID, testdbseed.DefaultProjectID)
	recorder := invocation.NewSQLRecorder(db)
	blobs := blobstore.Store{Root: t.TempDir()}
	runtime := &ProgramRuntime{
		Recorder:   recorder,
		Blobs:      blobs,
		Projector:  captureprojection.New(&secretmatch.Matcher{}, nil),
		Provenance: noopProgramProvenance{},
	}

	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 64 << 20})
	testutil.FailErr(t, "program memory", err)
	parsed, lease, err := parseProgram(t.Context(), memory, "command", "echo ok")
	testutil.FailErr(t, "parse program", err)
	defer func() { _ = parsed.Close() }()
	defer lease.Close()

	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	parentReceipt, err := recorder.Begin(t.Context(), invocation.Start{
		ProjectID:  testdbseed.DefaultProjectID,
		SessionID:  sessionID,
		ToolCallID: "call-rec",
		ToolName:   "command",
		Args:       map[string]any{"command": "echo ok"},
		Contract:   contract,
	})
	testutil.FailErr(t, "begin parent invocation", err)

	out := &tools.ToolInvocationOut{}
	run := &programRun{
		source:        "echo ok",
		memory:        memory,
		parentReceipt: parentReceipt.ID,
		tc: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sessionID, ToolCallID: "call-rec"},
			Effects:  tools.InvocationEffects{Out: out},
		},
	}
	run.root.Identity = toolcontract.ExecutionIdentity{
		ProgramID:   "prog-rec-receipt-fail",
		ExecutionID: "exec-rec-root",
	}

	admission := runtime.sessionResources(sessionID)
	outputs, err := invocation.NewProgramOutputRetention(t.Context(), recorder, blobs, sessionID, admission)
	testutil.FailErr(t, "new program output retention", err)
	testutil.FailErr(t, "restore output retention", outputs.Restore(t.Context()))
	defer func() { _ = outputs.Close(t.Context()) }()

	screening := captureprojection.StreamOptions{
		WorkingMemory: memory,
		Bounds: secretmatch.StreamBounds{
			InputBytes:   invocation.MaximumProgramInputBytes,
			OutputBytes:  invocation.MaximumProgramInputBytes,
			MemoryBytes:  32 << 20,
			DetectorWork: 1 << 30,
		},
	}
	testutil.FailErr(t, "beginProgram", runtime.beginProgram(t.Context(), run, outputs, lease.Plan, captureprojection.Scope{SessionID: sessionID}, screening))

	const body = "delivered record body\n"
	sum := sha256.Sum256([]byte(body))
	pin := toolcontract.SourcePin{
		SourceID:       "record:messages/m1",
		Representation: toolcontract.UTF8SourceBytes,
		SHA256:         hex.EncodeToString(sum[:]),
		StartByte:      0,
		EndByte:        int64(len(body)),
	}
	mapping := toolcontract.StreamSourceMapping{
		Source:          pin,
		SourceStartByte: 0,
		SourceEndByte:   int64(len(body)),
		OutputStartByte: 0,
		OutputEndByte:   int64(len(body)),
	}
	store := recorder.ProgramBlobStore(t.Context(), blobs)
	store.Dir = tooloutput.ToolOutputSpillDir
	spill, err := tooloutput.RetainScreenedStream(t.Context(), tooloutput.ScreenedReader(io.NopCloser(bytes.NewBufferString(body))), tooloutput.StreamSpillOptions{
		Store:         store,
		ClaimID:       run.root.Identity.ExecutionID + ":stdout",
		MaximumBytes:  1024,
		PreviewBytes:  64,
		Admission:     admission,
		WorkingMemory: memory,
		RetainedState: admission,
	})
	testutil.FailErr(t, "retain stdout stream", err)
	ref := invocation.ProgramOutputReference(run.root.Identity.ProgramID, "stdout")
	_, err = outputs.Attach(t.Context(), run.root.Identity.ProgramID, invocation.RetainedOutput{
		ExecutionID: run.root.Identity.ExecutionID,
		Stream:      "stdout",
		Reference:   ref,
		Complete:    true,
		Mappings:    []toolcontract.StreamSourceMapping{mapping},
	}, spill)
	testutil.FailErr(t, "attach stdout stream", err)

	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_record_delivery_receipt BEFORE INSERT ON invocation_program_deliveries BEGIN SELECT RAISE(ABORT, 'receipt write failed'); END`)
	testutil.FailErr(t, "install receipt failure trigger", err)

	out.AddEmittedRecordPin(tools.EmittedRecordPin{
		SourceID:     pin.SourceID,
		Relation:     "messages",
		EvidenceKind: "recall",
		RecordID:     "m1",
		Sink:         tools.RecordSinkStdout,
	})
	credited := map[string]bool{}
	commitRecordDelivery(
		t.Context(),
		recorder,
		admission,
		run,
		stubRecordSourceObserver{ref: "ev-ref-1"},
		run.root.Identity.ProgramID,
		ref,
		parentReceipt.ID,
		[]evidence.DeliveredLine{{Mapping: mapping, Bytes: []byte(body)}},
		credited,
	)
	settleRecordProvenance(run, []toolcontract.StreamSourceMapping{mapping}, credited)

	if !credited[pin.SourceID] {
		t.Fatal("record acknowledged by evidence owner was not marked credited after receipt failure")
	}
	if len(out.RecordDeliveries.Uncredited) != 0 {
		t.Fatalf("acknowledged record was falsely reported uncredited/cut: %+v", out.RecordDeliveries.Uncredited)
	}
}
