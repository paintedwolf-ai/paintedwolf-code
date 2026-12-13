package recall_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestResolveRecordSurfaceConservativeDenyAndRecordOnlyProjection(t *testing.T) {
	reg := recall.NewStockRecordRegistry()

	// 1. Explicit legacy operation deny overrides generic RecallAllowed.
	denied := recall.ResolveRecordSurface(reg, recall.RecordPolicyInput{
		RecallAllowed: true,
		OperationGrants: map[string]bool{
			"source_history": true,
			"worker_history": true,
			"read_findings":  true,
		},
		OperationDenies: map[string]bool{
			"source_history": true,
		},
	})
	if !denied.OfferRecall || denied.RecordOnly {
		t.Fatalf("expected full recall offer with view restriction, got %+v", denied)
	}
	if denied.AuthorizedViews["source.history"] {
		t.Fatal("explicitly denied source_history was widened by generic recall grant")
	}
	if !denied.AuthorizedViews["worker.history"] || !denied.AuthorizedViews["shared.findings"] {
		t.Fatalf("granted views missing: %+v", denied.AuthorizedViews)
	}
	if denied.AuthorizedViews["held.call"] || denied.AuthorizedViews["workflow.review"] {
		t.Fatalf("ungranted views must stay denied: %+v", denied.AuthorizedViews)
	}

	// 2. Former reader-only profile (general recall disallowed, legacy reader granted)
	// offers a record-only projection with only authorized views.
	readerOnly := recall.ResolveRecordSurface(reg, recall.RecordPolicyInput{
		RecallAllowed: false,
		OperationGrants: map[string]bool{
			"source_history": true,
		},
	})
	if !readerOnly.OfferRecall || !readerOnly.RecordOnly {
		t.Fatalf("expected record-only projection, got %+v", readerOnly)
	}
	if readerOnly.EvidenceQueryAllowed || readerOnly.HistoryAllowed || readerOnly.WidenAllowed {
		t.Fatalf("record-only projection must disallow query/history/widen: %+v", readerOnly)
	}
	if !readerOnly.AuthorizedViews["source.history"] || len(readerOnly.AuthorizedViews) != 1 {
		t.Fatalf("unexpected authorized views for reader-only profile: %+v", readerOnly.AuthorizedViews)
	}

	// ProjectRecordOnlySchema strips query/history/window/widen/limit and requires record.
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load recall schema", err)
	meta, ok := cfg.ToolMeta(recall.ToolName)
	if !ok {
		t.Fatal("recall schema missing")
	}
	recOnlySchema := recall.ProjectRecordOnlySchema(meta.ArgsSchema)
	testutil.FailErr(t, "record-only schema accepts record", tools.ValidateToolArgs(recOnlySchema, map[string]any{
		"record": map[string]any{"view": "source.history", "params": map[string]any{"mode": "overview"}},
	}))
	if tools.ValidateToolArgs(recOnlySchema, map[string]any{"query": "handle:read#1"}) == nil {
		t.Fatal("record-only schema accepted evidence query")
	}
	if tools.ValidateToolArgs(recOnlySchema, map[string]any{"history": map[string]any{"through_ord": 1}}) == nil {
		t.Fatal("record-only schema accepted history")
	}

	// Runtime Service.SetRecordOnly also blocks query/history while serving authorized views.
	f := newFixture(t)
	f.svc.SetRecordOnly(true)
	f.svc.SetRecordAuthorizer(readerOnly.Authorizer())
	_, err = f.svc.Answer(t.Context(), recall.Request{Query: "handle:read#1", Caller: coordinator()})
	var recDenied *recall.ErrRecordDenied
	if !errors.As(err, &recDenied) {
		t.Fatalf("expected ErrRecordDenied for query in record-only mode, got %v", err)
	}

	// 3. Explicit deny on entire recall successor hides all views and offers nothing.
	allDenied := recall.ResolveRecordSurface(reg, recall.RecordPolicyInput{
		RecallAllowed:          true,
		RecallExplicitlyDenied: true,
		OperationGrants:        map[string]bool{"source_history": true, "read_findings": true},
	})
	if allDenied.OfferRecall || len(allDenied.AuthorizedViews) != 0 {
		t.Fatalf("explicit recall deny must block all views: %+v", allDenied)
	}
}

func TestResolveRecordSurfaceExtensibleForCT06AndCT10(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	testutil.FailErr(t, "register job.output", reg.Register(recall.ViewSpec{
		Name:         "job.output",
		Operation:    "command_output",
		Description:  "Read job output.",
		ParamsSchema: map[string]any{"type": "object", "additionalProperties": false},
	}))
	testutil.FailErr(t, "register scan.query", reg.Register(recall.ViewSpec{
		Name:         "scan.query",
		Operation:    "scan_query",
		Description:  "Query scan findings.",
		ParamsSchema: map[string]any{"type": "object", "additionalProperties": false},
	}))

	decision := recall.ResolveRecordSurface(reg, recall.RecordPolicyInput{
		RecallAllowed: true,
		OperationGrants: map[string]bool{
			"command_output": true,
			"scan_query":     true,
		},
		OperationDenies: map[string]bool{
			"scan_query": true,
		},
	})
	if !decision.AuthorizedViews["job.output"] {
		t.Fatal("expected CT06 job.output to inherit command_output grant")
	}
	if decision.AuthorizedViews["scan.query"] {
		t.Fatal("expected CT10 scan.query to inherit conservative scan_query deny")
	}
}

func TestRecordOperationGateRunsBeforeHandler(t *testing.T) {
	reg := recall.NewStockRecordRegistry()
	invoked := 0
	testutil.FailErr(t, "bind worker.history", reg.BindHandler("worker.history", func(_ context.Context, _ recall.Caller, _ map[string]any) (*recall.RecordResult, error) {
		invoked++
		return &recall.RecordResult{View: "worker.history", Status: "ok"}, nil
	}))

	gateErr := errors.New("WORKFLOW_GATE_BLOCKED")
	allowAll := func(context.Context, recall.Caller, string) bool { return true }
	gate := func(_ context.Context, _ recall.Caller, view, op string, _ map[string]any) error {
		if view == "worker.history" && op == "worker_history" {
			return gateErr
		}
		return nil
	}

	_, err := reg.DispatchWithGate(t.Context(), coordinator(), allowAll, gate, recall.RecordRequest{
		View:   "worker.history",
		Params: map[string]any{"worker": "scout"},
	})
	if !errors.Is(err, gateErr) {
		t.Fatalf("expected gate error, got %v", err)
	}
	if invoked != 0 {
		t.Fatalf("handler was invoked %d times despite operation gate rejection", invoked)
	}
}
