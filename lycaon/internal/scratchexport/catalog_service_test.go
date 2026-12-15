package scratchexport

import (
	"context"
	"encoding/json"
	"errors"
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

	for name := range EligibleTools {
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
			got := ProjectSchema("recall", pre, tc.elig)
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

func TestServicePreflightAuthorizationAndFallbackEnvelope(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	svc := NewService(NewSessionQuota(4096), nil)

	// Ask/read-only write authorizer denies BEFORE invoking Frame.
	frameCalled := false
	_, err := svc.Publish(context.Background(), ServiceRequest{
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
	if _, err := svc.Preflight(context.Background(), scratchRoot, hostMetaRoot, "../escape.json", nil); !errors.Is(err, ErrInvalidDestination) {
		t.Fatalf("traversal err = %v, want ErrInvalidDestination", err)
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
