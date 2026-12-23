package toolsecrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testsecret"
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

func assertErrorTreeContainsNoSecret(t *testing.T, err error, secret string) {
	t.Helper()
	if err == nil {
		return
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("raw secret leaked in error text: %q", err.Error())
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			assertErrorTreeContainsNoSecret(t, child, secret)
		}
		return
	}
	if inner := errors.Unwrap(err); inner != nil {
		assertErrorTreeContainsNoSecret(t, inner, secret)
	}
}

// errorList cannot be compared, so an identity check on it would panic.
type errorList []error

func (l errorList) Error() string { return errors.Join(l...).Error() }

func TestReferenceEchoesInErrorAcceptsUncomparableErrors(t *testing.T) {
	const secretValue = "pw_synth_witness_beta"
	fx := testsecret.New(t, "proj-1", "root-1", "sess-1")
	token := fx.Put(t, "synthetic_witness", secretValue, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	res, err := fx.Service.Resolve(t.Context(), map[string]any{"op": token}, secretcap.ResolveContext{
		ProjectID: "proj-1", ChatSessionID: "root-1", SessionID: "sess-1", ToolName: "yq", ToolCallID: "call-1",
	})
	if err != nil {
		t.Fatalf("resolve synthetic secret: %v", err)
	}
	defer res.Finish(context.Background())

	cause := errors.New("disk full")
	for name, wrap := range map[string]func(error) error{
		"joined":  func(err error) error { return errors.Join(err, cause) },
		"wrapped": func(err error) error { return fmt.Errorf("publish: %w", err) },
	} {
		clean := wrap(errorList{cause})
		if got := ReferenceEchoesInError(res, clean).Error(); got != clean.Error() {
			t.Errorf("%s: clean error changed to %q", name, got)
		}
		echoed := ReferenceEchoesInError(res, wrap(errorList{errors.New("near " + secretValue)}))
		assertErrorTreeContainsNoSecret(t, echoed, secretValue)
	}
}

func TestReferenceEchoesInErrorScrubsTypedWrappingAndFailsClosed(t *testing.T) {
	const (
		secretValue   = "pw_synth_witness_alpha"
		numericSecret = "989123456789"
	)
	fx := testsecret.New(t, "proj-1", "root-1", "sess-1")
	token := fx.Put(t, "synthetic_witness", secretValue, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	numToken := fx.Put(t, "synthetic_numeric", numericSecret, secretcap.ScopeChat, secretcap.OriginGenerated).Reference

	res, err := fx.Service.Resolve(context.Background(), map[string]any{"op": token, "num": numToken}, secretcap.ResolveContext{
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

	sentinel := errors.New("storage write refused")
	innerCause := fmt.Errorf("detail=%s pin=%s: %w", secretValue, numericSecret, sentinel)
	reject := &toolrejection.ToolReject{
		Code:        policycode.MutationBrokeParse,
		Observation: "bad token " + secretValue,
		Data: map[string]any{
			"snippet":      "api_key: " + secretValue,
			"numeric_val":  json.Number(numericSecret),
			"nested_slice": []map[string]any{{"line": "val=" + secretValue}},
			"typed_struct": syntheticDiagnostic{Line: 2, Snippet: "token=" + secretValue},
			"key_map":      map[string]any{secretValue: "value=" + secretValue},
			"unsafe":       unmarshalablePayload{Leak: secretValue, Bad: func() {}},
		},
	}
	wrapped := fmt.Errorf("publication failed near %s: %w", secretValue, reject)
	joined := errors.Join(wrapped, innerCause)

	scrubbed := ReferenceEchoesInError(res, joined)
	if scrubbed == nil {
		t.Fatal("expected non-nil error")
	}

	// Safe classification must survive scrubbing for both ToolReject and sentinel errors.
	gotReject := toolrejection.AsToolReject(scrubbed)
	if gotReject == nil || gotReject.Code != policycode.MutationBrokeParse {
		t.Fatalf("ToolReject classification lost after scrub: %+v", gotReject)
	}
	if !errors.Is(scrubbed, sentinel) {
		t.Fatal("sentinel classification lost after scrub")
	}

	// Walking Unwrap / Unwrap() []error must never expose an unscreened cause.
	assertErrorTreeContainsNoSecret(t, scrubbed, secretValue)
	assertErrorTreeContainsNoSecret(t, scrubbed, numericSecret)
	if !strings.Contains(scrubbed.Error(), token) {
		t.Fatalf("expected reference token in scrubbed Error(), got %q", scrubbed.Error())
	}

	// Consumer boundary: marshaling the scrubbed ToolReject to JSON must succeed
	// (including scrubbed numeric secret replaced by nonnumeric reference token)
	// and contain zero raw secret bytes.
	serialized, mErr := json.Marshal(gotReject)
	if mErr != nil {
		t.Fatalf("json.Marshal(scrubbed ToolReject) failed: %v", mErr)
	}
	if strings.Contains(string(serialized), secretValue) || strings.Contains(string(serialized), numericSecret) {
		t.Fatalf("serialized ToolReject leaked raw secret: %s", string(serialized))
	}
	if !strings.Contains(string(serialized), numToken) {
		t.Fatalf("serialized ToolReject missing numeric reference token: %s", string(serialized))
	}
	if gotReject.Data["unsafe"] != unsafeScrubPlaceholder {
		t.Fatalf("unserializable payload must fail closed to %q, got %#v", unsafeScrubPlaceholder, gotReject.Data["unsafe"])
	}
}
