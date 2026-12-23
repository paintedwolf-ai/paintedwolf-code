package toolexecution

import (
	"errors"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"testing"
)

func validateNativeSecretSlots(contract toolcontract.Contract, args map[string]any) error {
	return validateNativeSecretSlotsDetailed(toolcontract.OperationFacts{Contract: contract}, nil, args)
}

func TestNativeSecretReferencesRequireExplicitValueSinks(t *testing.T) {
	reference := secretmatch.ReferenceToken("123e4567-e89b-42d3-a456-426614174000")
	contract := toolcontract.Contract{SecretReferenceSurface: toolcontract.SecretSurfaceFile, SecretReferenceArgs: []string{"content"}}
	for _, key := range []string{"executable", "script", "destination", "path"} {
		err := validateNativeSecretSlots(contract, map[string]any{key: reference})
		var rejection *toolrejection.ToolReject
		if !errors.As(err, &rejection) || rejection.Code != policycode.SecretReferenceOutsideSink {
			t.Fatalf("undeclared %s: got %v, want SECRET_REFERENCE_OUTSIDE_SINK", key, err)
		}
	}
	if err := validateNativeSecretSlots(contract, map[string]any{"content": reference}); err != nil {
		t.Fatalf("declared content sink rejected: %v", err)
	}
	if err := validateNativeSecretSlots(contract, map[string]any{"script": "{{paintedwolf-secret:broken}}"}); err == nil {
		t.Fatal("malformed undeclared reference accepted")
	}
	contract.SecretReferenceArgs = nil
	if err := validateNativeSecretSlots(contract, map[string]any{"content": reference}); err == nil {
		t.Fatal("native nil slots inherited structured whole-tree authority")
	}
	if err := validateNativeSecretSlots(contract, map[string]any{"script": reference, "resolve_secret_references": false}); err != nil {
		t.Fatalf("explicit literal reference rejected: %v", err)
	}
	contract.SecretReferenceSurface = toolcontract.SecretSurfaceNone
	if err := validateNativeSecretSlots(contract, map[string]any{"script": reference}); err != nil {
		t.Fatalf("nonresolving operation lost literal behavior: %v", err)
	}
}
