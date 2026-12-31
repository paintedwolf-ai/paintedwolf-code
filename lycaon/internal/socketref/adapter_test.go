package socketref

import (
	"encoding/json"
	"runtime"
	"testing"
)

func TestBindingPreservesSavedInterpretation(t *testing.T) {
	var wantImplicit Enforcement
	switch runtime.GOOS {
	case "linux":
		wantImplicit = RetainedObject
	case "darwin":
		wantImplicit = KernelPathname
	default:
		wantImplicit = NoRealization
	}

	var legacy Binding
	if err := json.Unmarshal([]byte(`{}`), &legacy); err != nil {
		t.Fatalf("unmarshal legacy binding: %v", err)
	}
	if legacy.Enforcement != "" {
		t.Fatalf("unexpected explicit enforcement on legacy binding: %q", legacy.Enforcement)
	}
	if got := legacy.Mode(); got != wantImplicit {
		t.Fatalf("implicit saved binding on %s = %q, want %q", runtime.GOOS, got, wantImplicit)
	}
	if err := legacy.ValidateShape(); err != nil {
		t.Fatalf("legacy empty binding shape=%v", err)
	}

	var legacyWithID Binding
	if err := json.Unmarshal([]byte(`{"id":"legacy-id"}`), &legacyWithID); err != nil {
		t.Fatalf("unmarshal legacy binding with id: %v", err)
	}
	if got := legacyWithID.Mode(); got != wantImplicit {
		t.Fatalf("implicit saved binding with id on %s = %q, want %q", runtime.GOOS, got, wantImplicit)
	}
	err := legacyWithID.ValidateShape()
	if wantImplicit == RetainedObject && err != nil {
		t.Fatalf("legacy retained binding with id rejected on %s: %v", runtime.GOOS, err)
	}
	if wantImplicit != RetainedObject && err == nil {
		t.Fatalf("legacy %s binding with id accepted on %s", wantImplicit, runtime.GOOS)
	}

	for _, enforcement := range []Enforcement{NoRealization, KernelPathname, RetainedObject} {
		if got := (Binding{Enforcement: enforcement}).Mode(); got != enforcement {
			t.Fatalf("saved %s binding changed to %s", enforcement, got)
		}
	}
	if err := (Binding{Enforcement: NoRealization}).ValidateShape(); err != nil {
		t.Fatalf("unavailable intent shape=%v", err)
	}
	if err := (Binding{Enforcement: NoRealization, ID: "invented"}).ValidateShape(); err == nil {
		t.Fatal("unavailable intent carried invented retained authority")
	}
	if _, err := (Binding{Enforcement: NoRealization}).Acquire(); err == nil {
		t.Fatal("unavailable realization acquired authority")
	}
}
