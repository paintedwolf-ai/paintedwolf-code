package scratchexport

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProjectSchemaEligibilityMatrix(t *testing.T) {
	baseSchema := func() map[string]any {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
			},
			"additionalProperties": false,
		}
	}

	fullElig := ProjectionEligibility{
		SessionScratchAccessible: true,
		HasReader:                true,
		CanWriteScratch:          true,
	}

	for name := range eligibleTools {
		got := ProjectSchema(name, baseSchema(), fullElig)
		props := got["properties"].(map[string]any)
		if _, ok := props[SaveAsArgName]; !ok {
			t.Errorf("eligible tool %q missing save_as under full eligibility", name)
		}
	}

	// Non-eligible tools never get save_as.
	for _, nonEligible := range []string{"read", "write", "command", "ask_user", "python"} {
		got := ProjectSchema(nonEligible, baseSchema(), fullElig)
		props := got["properties"].(map[string]any)
		if _, ok := props[SaveAsArgName]; ok {
			t.Errorf("non-eligible tool %q unexpectedly received save_as", nonEligible)
		}
	}

	// HasEffectiveReader requires command or python (never read alone).
	if !HasEffectiveReader([]string{"command"}) || !HasEffectiveReader([]string{"python"}) {
		t.Fatalf("command and python must qualify as effective readers")
	}
	if HasEffectiveReader([]string{"read", "recall"}) {
		t.Fatalf("read/recall alone must not qualify as an effective command/Python reader")
	}

	// Any missing gate withholds save_as (including stripping if pre-populated).
	withheldCases := []struct {
		name string
		elig ProjectionEligibility
	}{
		{"no_scratch", ProjectionEligibility{SessionScratchAccessible: false, HasReader: true, CanWriteScratch: true}},
		{"no_reader", ProjectionEligibility{SessionScratchAccessible: true, HasReader: false, CanWriteScratch: true}},
		{"read_only_ask", ProjectionEligibility{SessionScratchAccessible: true, HasReader: true, CanWriteScratch: false}},
	}
	for _, tc := range withheldCases {
		t.Run(tc.name, func(t *testing.T) {
			pre := baseSchema()
			pre["properties"].(map[string]any)[SaveAsArgName] = SaveAsPropertySchema()
			got := ProjectSchema("command_output", pre, tc.elig)
			props := got["properties"].(map[string]any)
			if _, ok := props[SaveAsArgName]; ok {
				t.Fatalf("%s: save_as must be withheld", tc.name)
			}
		})
	}

	// Deferred schemas get identical projection.
	deferred := map[string]map[string]any{
		"fetch_url": baseSchema(),
		"command":   baseSchema(),
	}
	projected := ProjectDeferredSchemas(deferred, fullElig)
	if _, ok := projected["fetch_url"]["properties"].(map[string]any)[SaveAsArgName]; !ok {
		t.Fatalf("deferred fetch_url missing save_as")
	}
	if _, ok := projected["command"]["properties"].(map[string]any)[SaveAsArgName]; ok {
		t.Fatalf("deferred command unexpectedly received save_as")
	}
}

func TestServicePreflightFailClosedNilAuthorizerAndDestinationEffect(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	svc := NewService(NewSessionQuota(4096), nil)

	// Nil authorizer MUST fail closed (absent authority) BEFORE invoking Frame.
	frameCalled := false
	_, err := svc.Publish(context.Background(), ServiceRequest{
		SessionID:      "sess-nil-auth",
		InvocationID:   "inv-nil-auth-1",
		ScratchRoot:    scratchRoot,
		HostMetaRoot:   hostMetaRoot,
		Destination:    "out.json",
		AuthorizeWrite: nil,
		Frame: func(limit int64) (FramedPayload, error) {
			frameCalled = true
			return FrameText([]byte("nope"), limit, false, nil)
		},
	})
	if !errors.Is(err, ErrWriteNotAuthorized) {
		t.Fatalf("nil authorizer err = %v, want ErrWriteNotAuthorized", err)
	}
	if frameCalled {
		t.Fatalf("Frame ran despite nil authorizer")
	}

	// Ask/read-only write authorizer denies BEFORE invoking Frame.
	_, err = svc.Publish(context.Background(), ServiceRequest{
		SessionID:    "sess-ask",
		InvocationID: "inv-ask-1",
		ScratchRoot:  scratchRoot,
		HostMetaRoot: hostMetaRoot,
		Destination:  "out.json",
		AuthorizeWrite: func(context.Context, Destination) error {
			return ErrWriteNotAuthorized
		},
		Frame: func(limit int64) (FramedPayload, error) {
			frameCalled = true
			return FrameText([]byte("nope"), limit, false, nil)
		},
	})
	if !errors.Is(err, ErrWriteNotAuthorized) {
		t.Fatalf("read-only authorize err = %v, want ErrWriteNotAuthorized", err)
	}
	if frameCalled {
		t.Fatalf("Frame ran despite ErrWriteNotAuthorized")
	}

	// Traversal destination fails preflight before authorization/producer.
	allowAll := func(context.Context, Destination) error { return nil }
	if _, err := svc.Preflight(context.Background(), scratchRoot, hostMetaRoot, "../escape.json", allowAll); !errors.Is(err, ErrInvalidDestination) {
		t.Fatalf("traversal err = %v, want ErrInvalidDestination", err)
	}

	// DestinationEffect includes normalized path in preview, grant, conflict key, and audit.
	// Every producer's effect names its own tool in the grant identity.
	for producer := range eligibleTools {
		eff, err := BuildDestinationEffect(producer, "@scratch/reports/findings.jsonl")
		testutil.FailErr(t, "BuildDestinationEffect "+producer, err)
		if eff.GrantIdentity != "save_as:"+producer+":@scratch/reports/findings.jsonl" ||
			!strings.Contains(eff.ApprovalPreview, producer) || eff.AuditFields["save_as_tool"] != producer {
			t.Fatalf("%s: unexpected DestinationEffect: %+v", producer, eff)
		}
	}
	eff, err := BuildDestinationEffect("command_output", "@scratch/reports/findings.jsonl")
	testutil.FailErr(t, "BuildDestinationEffect", err)
	if eff.NormalizedPath != "@scratch/reports/findings.jsonl" ||
		eff.BatchConflictKey != "scratch_write:@scratch/reports/findings.jsonl" ||
		!strings.Contains(eff.ApprovalPreview, "@scratch/reports/findings.jsonl") ||
		eff.AuditFields["save_as_normalized"] != "@scratch/reports/findings.jsonl" {
		t.Fatalf("unexpected DestinationEffect: %+v", eff)
	}

	// AttachExportFailure preserves original JSON result alongside export_error.
	attached := AttachExportFailure(`{"status":"ok","items":[1,2]}`, "@scratch/out.json", ErrQuotaExceeded)
	var parsed map[string]any
	testutil.FailErr(t, "unmarshal attached JSON", json.Unmarshal([]byte(attached), &parsed))
	if parsed["status"] != "ok" {
		t.Fatalf("original status lost: %+v", parsed)
	}
	expErr, ok := parsed["export_error"].(map[string]any)
	if !ok || expErr["code"] != "SCRATCH_EXPORT_QUOTA_EXCEEDED" {
		t.Fatalf("missing structured export_error: %+v", parsed)
	}
}
