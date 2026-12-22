package toolsecrets

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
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

func testSecretResolution(t *testing.T, id, value string) *secretcap.Resolution {
	t.Helper()
	token := secretmatch.ReferenceToken(id)
	res, err := secretcap.Resolve(context.Background(), map[string]any{"op": token}, func(_ context.Context, gotID string) (secretcap.ResolvedSecret, error) {
		if gotID != id {
			return secretcap.ResolvedSecret{}, errors.New("unknown secret")
		}
		return secretcap.ResolvedSecret{Value: value, Name: "synthetic_witness"}, nil
	}, secretcap.ResolveContext{ToolName: "yq"})
	if err != nil {
		t.Fatalf("resolve synthetic secret: %v", err)
	}
	return res
}

func TestReferenceEchoesInErrorScrubsTypedWrappingAndFailsClosed(t *testing.T) {
	const (
		secretID    = "01960000-0000-7000-8000-000000009901"
		secretValue = "pw_synth_witness_989_alpha"
	)
	res := testSecretResolution(t, secretID, secretValue)
	defer res.Finish(context.Background())

	token := secretmatch.ReferenceToken(secretID)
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
