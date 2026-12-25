package main

import "testing"

func TestCodegenMappersRefuseUnknownValues(t *testing.T) {
	t.Parallel()

	if _, err := multiRootIdent("unknown"); err == nil {
		t.Fatal("multiRootIdent accepted unknown capability")
	}
	if _, err := reversibilityConstant("unknown"); err == nil {
		t.Fatal("reversibilityConstant accepted unknown value")
	}
	if _, err := turnOrderConstant("unknown"); err == nil {
		t.Fatal("turnOrderConstant accepted unknown value")
	}
	if _, err := batchConstant("unknown"); err == nil {
		t.Fatal("batchConstant accepted unknown value")
	}
	if got, err := sessionScopeConstant(""); err != nil || got != "SessionScopeAny" {
		t.Fatalf("sessionScopeConstant(\"\") = (%q, %v), want SessionScopeAny", got, err)
	}
	if _, err := sessionScopeConstant("unknown"); err == nil {
		t.Fatal("sessionScopeConstant accepted unknown value")
	}
	if _, err := secretSurfaceConstant("unknown"); err == nil {
		t.Fatal("secretSurfaceConstant accepted unknown value")
	}
	if _, err := lifecycleConstant("unknown"); err == nil {
		t.Fatal("lifecycleConstant accepted unknown value")
	}
	if _, err := capabilitiesConstant([]string{"unknown_cap"}); err == nil {
		t.Fatal("capabilitiesConstant accepted unknown value")
	}
}
