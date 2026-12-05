package invocation_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type inputCaptureQuota struct {
	outputQuota
	detector int64
}

func (q *inputCaptureQuota) ReserveBytes(_ context.Context, n int64) error {
	q.detector += n
	return nil
}
func (q *inputCaptureQuota) ReleaseBytes(n int64) { q.detector -= n }

func TestProgramReviewedInputCaptureScreensOriginalBytesAndRetainsIndependentProgress(t *testing.T) {
	f := newProgramReceiptFixture(t)
	child := f.child(t)
	quota := &inputCaptureQuota{}
	outputs, err := invocation.NewProgramOutputRetention(t.Context(), f.recorder, blobstore.Store{Root: t.TempDir()}, f.session, quota)
	testutil.FailErr(t, "admit real invocation output lifetime", err)
	testutil.FailErr(t, "reconstruct prior durable outputs", outputs.Restore(t.Context()))
	const protected = "fixture-protected-value"
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{Name: "token", Secret: protected, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle, Source: secretmatch.SourceRememberedMatch, NonDisclosable: true}}
	})
	capture := invocation.ProgramInputCapture{Outputs: outputs, State: quota, Projector: captureprojection.New(matcher, nil), ProgramID: f.program, Scope: captureprojection.Scope{RootSessionID: f.session, SessionID: f.session}, Screening: captureprojection.StreamOptions{WorkingMemory: quota, Bounds: secretmatch.StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 30}}, MaximumNodes: 1024, MaximumDepth: 64}
	original := map[string]any{"path": "raw\xff/" + protected, "count": json.Number("9007199254740993")}
	reviewed, releaseReview, err := toolcontract.NewReviewedOperationInputs(t.Context(), quota, original)
	testutil.FailErr(t, "freeze real lossless opaque-reference input", err)
	recorder := invocation.ProgramAdmissionRecorder{Recorder: f.recorder, Inputs: capture}
	testutil.FailErr(t, "screen retain and durably mark actual native child", recorder.BeforeNativeOwner(t.Context(), child, "actual-model-call", reviewed))
	var reference, digest, representation string
	testutil.FailErr(t, "read actual reviewed provenance", f.database.QueryRowContext(t.Context(), `SELECT reviewed_arguments_ref,reviewed_arguments_digest,reviewed_arguments_representation FROM invocation_program_executions WHERE id=?`, child.Invocation().Identity.ExecutionID).Scan(&reference, &digest, &representation))
	if digest != reviewed.ArgumentsDigest() || representation != toolcontract.LosslessOperationArgumentsV1 {
		t.Fatal("screened inspection replaced actual reviewed identity")
	}
	reader, err := outputs.Open(t.Context(), f.session, f.program, reference)
	testutil.FailErr(t, "fetch actual retained inspection body", err)
	body, err := io.ReadAll(reader.Reader)
	testutil.FailErr(t, "read bounded fixture inspection body", err)
	testutil.FailErr(t, "close inspection reader", reader.Reader.Close())
	sum := sha256.Sum256(body)
	inspection, releaseInspection, err := toolcontract.RestoreReviewedOperationInputs(t.Context(), quota, representation, hex.EncodeToString(sum[:]), string(body))
	testutil.FailErr(t, "restore explicit screened inspection representation", err)
	arguments, releaseArguments, err := inspection.Arguments(t.Context(), quota)
	testutil.FailErr(t, "decode screened original-byte scalar representation", err)
	value := arguments["path"].(string)
	if !strings.Contains(value, "\xff") || strings.Contains(value, protected) || arguments["count"] != json.Number("9007199254740993") {
		t.Fatalf("lossy or unscreened inspection: %#v", arguments)
	}
	if original["path"] != "raw\xff/"+protected {
		t.Fatal("inspection mutated live owner input")
	}
	releaseArguments()
	releaseInspection()
	releaseReview()
	progressIdentity := toolcontract.ProgramProgressIdentity{ProgramID: f.program, ExecutionID: uuid.NewString(), ActorID: "fixture-person", SessionID: f.session, RootSessionID: f.session, Scope: toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope}}
	progressReview, releaseProgress, err := toolcontract.NewReviewedOperationInputs(t.Context(), quota, map[string]any{"replace": []any{map[string]any{"label": "fixture"}}})
	testutil.FailErr(t, "freeze actual envelope review", err)
	testutil.FailErr(t, "retain and mark independent progress envelope", recorder.BeforeProgressOwner(t.Context(), progressIdentity, "actual-model-call", progressReview))
	releaseProgress()
	var envelopeInputs, children, observations int
	testutil.FailErr(t, "inspect envelope input without fake child", f.database.QueryRowContext(t.Context(), `SELECT count(*) FROM invocation_program_outputs WHERE program_id=? AND execution_id IS NULL AND initiating_claim_id=?`, f.program, progressIdentity.ExecutionID).Scan(&envelopeInputs))
	testutil.FailErr(t, "inspect actual dynamic child count", f.database.QueryRowContext(t.Context(), `SELECT count(*) FROM invocation_program_executions WHERE program_id=?`, f.program).Scan(&children))
	testutil.FailErr(t, "input capture is not delivered source evidence", f.database.QueryRowContext(t.Context(), `SELECT count(*) FROM evidence_records WHERE session_id=?`, f.session).Scan(&observations))
	if envelopeInputs != 1 || children != 1 || observations != 0 || quota.detector != 0 || quota.memory != 0 {
		t.Fatalf("capture invented child/evidence or leaked detector scratch: envelope=%d children=%d observations=%d quota=%+v", envelopeInputs, children, observations, quota)
	}
	_, err = f.database.ExecContext(t.Context(), `DELETE FROM invocation_programs WHERE id=?`, f.program)
	testutil.FailErr(t, "release fixture durable references", err)
	testutil.FailErr(t, "collect actual inspection bodies", outputs.Close(t.Context()))
	if quota.state != 0 || quota.disk != 0 {
		t.Fatalf("inspection retention leaked leases: %+v", quota)
	}
}

// A07 host-boundary screening: a managed secret value passed through real
// ProgramInputCapture screening (arguments.command) and through the
// receipt.Command fallback (carrying only the managed secret reference) never
// appears in CommandActivity.ProcessTarget, ActionDescriptor.RowTarget,
// serialized API responses, receipt documents, or receipt search.
func TestProcessTargetHostBoundarySecretScreening(t *testing.T) {
	f := newProgramReceiptFixture(t)
	quota := &inputCaptureQuota{}
	outputs, err := invocation.NewProgramOutputRetention(t.Context(), f.recorder, blobstore.Store{Root: t.TempDir()}, f.session, quota)
	testutil.FailErr(t, "admit output lifetime", err)
	testutil.FailErr(t, "restore durable outputs", outputs.Restore(t.Context()))
	t.Cleanup(func() { _ = outputs.Close(context.Background()) })

	const secretValue = "pw-synthetic-managed-secret-9f8e7d6c"
	secretRef := secretmatch.ReferenceToken("123e4567-e89b-42d3-a456-426614174000")
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Name:           "api_token",
			Secret:         secretValue,
			RuleID:         secretmatch.ManagedRuleID,
			Title:          secretmatch.ManagedRuleTitle,
			Source:         secretmatch.SourceRememberedMatch,
			NonDisclosable: true,
		}}
	})
	capture := invocation.ProgramInputCapture{
		Outputs:      outputs,
		State:        quota,
		Projector:    captureprojection.New(matcher, nil),
		ProgramID:    f.program,
		Scope:        captureprojection.Scope{RootSessionID: f.session, SessionID: f.session},
		Screening:    captureprojection.StreamOptions{WorkingMemory: quota, Bounds: secretmatch.StreamBounds{InputBytes: 1 << 20, OutputBytes: 1 << 20, MemoryBytes: 32 << 20, DetectorWork: 1 << 30}},
		MaximumNodes: 1024,
		MaximumDepth: 64,
	}
	admission := invocation.ProgramAdmissionRecorder{Recorder: f.recorder, Inputs: capture}

	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "read command language catalog", err)
	var externalSpec toolcontract.CommandSpecification
	for _, spec := range catalog.Commands {
		if spec.Name == "external" {
			externalSpec = spec
			break
		}
	}
	if externalSpec.Name != "external" {
		t.Fatal("external command specification missing from catalog")
	}
	commandContract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	commandContract.SecretReferenceArgs = []string{"command", "argument_values", "environment_values"}
	definition, err := toolcontract.NewOperationDefinition(toolcontract.OperationFacts{
		Identity:          "command",
		Version:           2,
		Contract:          commandContract,
		Arguments:         json.RawMessage(`{"type":"object"}`),
		Commands:          []toolcontract.CommandSpecification{externalSpec},
		Resources:         catalog.Language.Limits,
		ProgressGate:      toolcontract.ProgressExistingAdmission,
		RejectionContract: "command",
		Streams:           toolcontract.StreamContract{Input: "exact process stdin bytes", Output: "exact process stdout bytes", Error: "process stderr; typed host refusals", Statuses: map[int]string{0: "process exit status"}},
	})
	testutil.FailErr(t, "freeze external command operation", err)

	prepareExternal := func(nodeID, canonical string, inputs map[string]any) {
		t.Helper()
		in := toolcontract.OperationInvocation{
			Kind:          toolcontract.ProgramChildInvocation,
			Identity:      toolcontract.ExecutionIdentity{ProgramID: f.program, NodeID: nodeID, ExecutionID: uuid.NewString(), ParentExecutionID: f.root},
			ActorID:       "fixture-person",
			SessionID:     f.session,
			Scope:         toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope},
			SourceUnitID:  "submitted",
			Span:          f.span,
			CatalogDigest: toolcontract.LanguageCatalogDigest(),
		}
		reviewed, release, err := toolcontract.NewReviewedOperationInputs(t.Context(), quota, inputs)
		testutil.FailErr(t, "freeze external reviewed inputs", err)
		defer release()
		_, err = capture.PrepareChild(t.Context(), toolcontract.ProgramChildStart{
			ParentReceiptID: f.parent,
			Invocation:      in,
			Definition:      definition,
			ExpandedInputs:  reviewed,
			Canonical:       canonical,
		})
		testutil.FailErr(t, "prepare screened external child", err)
		bound, err := toolcontract.BindOperation(definition, in, externalSpec.Name, externalSpec.Effects[0].Mode, nil)
		testutil.FailErr(t, "bind external operation", err)
		testutil.FailErr(t, "admit screened external child", admission.BeforeNativeOwner(t.Context(), bound, f.call, reviewed))
	}

	// Path 1: arguments.command screened through real captureprojection.Projector.
	prepareExternal("cat-node", "/usr/bin/curl -H 'Authorization: "+secretRef+"' https://example.test", map[string]any{
		"command":    "/usr/bin/curl -H 'Authorization: Bearer " + secretValue + "' https://example.test",
		"executable": "/usr/bin/curl",
	})
	// Path 2: receipt.Command fallback (no arguments.command; canonical carries only managed reference).
	prepareExternal("untaken-node", "/usr/bin/curl -H 'X-Token: "+secretRef+"' https://fallback.test", map[string]any{
		"executable": "/usr/bin/curl",
	})

	page, err := f.recorder.ReadProgramPage(t.Context(), f.session, f.program, "", 10)
	testutil.FailErr(t, "read program page", err)
	if len(page.Activities) != 2 {
		t.Fatalf("expected 2 external process activities, got %d: %+v", len(page.Activities), page.Activities)
	}

	// Verify row targets, subjects, action descriptors, and serialized API JSON.
	pageJSON, err := json.Marshal(page)
	testutil.FailErr(t, "marshal program page API payload", err)
	if strings.Contains(string(pageJSON), secretValue) {
		t.Fatalf("secret value leaked into ReadProgramPage API payload: %s", pageJSON)
	}

	submitted := "/usr/bin/curl -H 'Authorization: " + secretRef + "' https://example.test"
	toolResult := wire.ToolResult{Tool: "command", ToolCallID: f.call, ToolArgs: map[string]any{"command": submitted}}
	for i, act := range page.Activities {
		if act.ProcessTarget == "" || !strings.HasPrefix(act.ProcessTarget, "curl ") {
			t.Fatalf("activity %d process_target = %q, want shortened curl command", i, act.ProcessTarget)
		}
		if strings.Contains(act.ProcessTarget, secretValue) || strings.Contains(act.Subject, secretValue) {
			t.Fatalf("activity %d leaked secret value: target=%q subject=%q", i, act.ProcessTarget, act.Subject)
		}
		desc := actioncard.ForActivity(page.Program, act, toolResult, nil)
		if desc.RowTarget != act.ProcessTarget {
			t.Fatalf("activity %d descriptor row_target = %q, want %q", i, desc.RowTarget, act.ProcessTarget)
		}
		descJSON, err := json.Marshal(desc)
		testutil.FailErr(t, "marshal action descriptor", err)
		if strings.Contains(string(descJSON), secretValue) {
			t.Fatalf("activity %d leaked secret value into ActionDescriptor API JSON: %s", i, descJSON)
		}
	}
	if !strings.Contains(page.Activities[1].ProcessTarget, secretRef) {
		t.Fatalf("fallback activity lost managed reference: %q", page.Activities[1].ProcessTarget)
	}

	// Verify receipt document API and receipt search never expose or match secretValue.
	scopes := []invocation.ReceiptScope{{ProgramID: f.program}}
	doc, err := f.recorder.ReadReceiptDocument(t.Context(), f.session, scopes, "", 0, 100)
	testutil.FailErr(t, "read receipt document", err)
	for _, row := range doc.Rows {
		if strings.Contains(row.Text, secretValue) {
			t.Fatalf("receipt document row %d leaked secret value: %s", row.Index, row.Text)
		}
	}
	searchRes, err := f.recorder.SearchReceiptDocument(t.Context(), f.session, scopes, invocation.ReceiptSearch{
		Revision:      doc.Revision,
		Query:         secretValue,
		CaseSensitive: false,
		Limit:         20,
	})
	testutil.FailErr(t, "search receipt document for secret value", err)
	if len(searchRes.Matches) != 0 {
		t.Fatalf("receipt search matched protected secret value: %+v", searchRes.Matches)
	}
}
