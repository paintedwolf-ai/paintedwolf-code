package toolsecrets

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretcap/testsecret"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type syntheticDiagnostic struct {
	Line    int    `json:"line"`
	Snippet string `json:"snippet"`
}

type unmarshalablePayload struct {
	Leak string
	Bad  func()
}

func TestReferenceEchoesInErrorScrubsTypedWrappingAndFailsClosed(t *testing.T) {
	const secretValue = "pw_synth_witness_989_alpha"
	fx := testsecret.New(t, "proj-1", "root-1", "sess-1")
	token := fx.Put(t, "synthetic_witness", secretValue, secretcap.ScopeChat, secretcap.OriginGenerated).Reference

	res, err := fx.Service.Resolve(context.Background(), map[string]any{"op": token}, secretcap.ResolveContext{
		ProjectID:     "proj-1",
		ChatSessionID: "root-1",
		SessionID:     "sess-1",
		ToolName:      "yq",
		ToolCallID:    "call-1",
	})
	if err != nil {
		t.Fatalf("resolve synthetic secret: %v", err)
	}
	defer res.Finish(context.Background())

	reject := &toolrejection.ToolReject{
		Code:        "SYNTAX_HEALTH_REFUSED",
		Observation: "bad token " + secretValue,
		Data: map[string]any{
			"snippet":      "api_key: " + secretValue,
			"nested_slice": []map[string]any{{"line": "val=" + secretValue}},
			"typed_struct": syntheticDiagnostic{Line: 2, Snippet: "token=" + secretValue},
			"key_map":      map[string]any{secretValue: "value=" + secretValue},
			"unsafe":       unmarshalablePayload{Leak: secretValue, Bad: func() {}},
		},
	}
	wrapped := fmt.Errorf("publication failed near %s: %w", secretValue, reject)

	scrubbed := ReferenceEchoesInError(res, wrapped)
	if scrubbed == nil {
		t.Fatal("expected non-nil error")
	}

	// Safe classification must survive scrubbing.
	gotReject := toolrejection.AsToolReject(scrubbed)
	if gotReject == nil || gotReject.Code != "SYNTAX_HEALTH_REFUSED" {
		t.Fatalf("classification lost after scrub: %+v", gotReject)
	}
	if strings.Contains(scrubbed.Error(), secretValue) {
		t.Fatalf("raw secret leaked in wrapped Error(): %q", scrubbed.Error())
	}
	if !strings.Contains(scrubbed.Error(), token) {
		t.Fatalf("expected reference token in wrapped Error(), got %q", scrubbed.Error())
	}
	if strings.Contains(gotReject.Observation, secretValue) || !strings.Contains(gotReject.Observation, token) {
		t.Fatalf("Observation not scrubbed: %q", gotReject.Observation)
	}
	if s, _ := gotReject.Data["snippet"].(string); strings.Contains(s, secretValue) || !strings.Contains(s, token) {
		t.Fatalf("snippet not scrubbed: %#v", gotReject.Data["snippet"])
	}
	if sl, ok := gotReject.Data["nested_slice"].([]map[string]any); !ok || len(sl) != 1 || strings.Contains(fmt.Sprint(sl[0]["line"]), secretValue) || !strings.Contains(fmt.Sprint(sl[0]["line"]), token) {
		t.Fatalf("nested_slice not scrubbed: %#v", gotReject.Data["nested_slice"])
	}
	if st, ok := gotReject.Data["typed_struct"].(map[string]any); !ok || strings.Contains(fmt.Sprint(st["snippet"]), secretValue) || !strings.Contains(fmt.Sprint(st["snippet"]), token) {
		t.Fatalf("typed_struct not scrubbed: %#v", gotReject.Data["typed_struct"])
	}
	if km, ok := gotReject.Data["key_map"].(map[string]any); !ok || strings.Contains(fmt.Sprint(km), secretValue) {
		t.Fatalf("key_map leaked secret: %#v", gotReject.Data["key_map"])
	}
	if gotReject.Data["unsafe"] != unsafeScrubPlaceholder {
		t.Fatalf("unserializable payload must fail closed to %q, got %#v", unsafeScrubPlaceholder, gotReject.Data["unsafe"])
	}
}
