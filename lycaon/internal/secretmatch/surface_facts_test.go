package secretmatch

import (
	"strings"
	"testing"
)

// Redaction support and its explanation are mutually exclusive.
func TestSurfaceRedactionIsExactlyOneAnswer(t *testing.T) {
	if len(surfaceFacts) == 0 {
		t.Fatal("surfaceFacts is empty")
	}
	for surface := range surfaceFacts {
		if strings.TrimSpace(surface.Label()) == "" {
			t.Errorf("%q has no label", surface)
		}
		note := strings.TrimSpace(surface.RedactionNote())
		if surface.CanRedact() != (note == "") {
			t.Errorf("%q: CanRedact=%v note=%q", surface, surface.CanRedact(), note)
		}
	}
}

// ParseScreenSurface accepts every surface with declared facts and rejects undeclared values.
func TestParseScreenSurfaceValidatesDeclaredSet(t *testing.T) {
	for want := range surfaceFacts {
		got, ok := ParseScreenSurface(string(want))
		if !ok || got != want {
			t.Errorf("ParseScreenSurface(%q) = (%q, %v), want (%q, true)", want, got, ok, want)
		}
		if got.DestinationKind() == "" || !got.AcceptsDestination(got.DestinationKind()) {
			t.Errorf("%q: destination kind = %q, want accepted non-empty kind", got, got.DestinationKind())
		}
	}
	for _, undeclared := range []string{"", "   ", "model", "surface_nobody_declared"} {
		if got, ok := ParseScreenSurface(undeclared); ok {
			t.Errorf("ParseScreenSurface(%q) = (%q, true), want false", undeclared, got)
		}
	}
}

// Unknown surfaces default to non-redactable.
func TestUnknownSurfaceFallsBackToStatedNoRedaction(t *testing.T) {
	unknown := ScreenSurface("surface_nobody_declared")
	if unknown.CanRedact() {
		t.Error("an unlisted surface claimed rewrite safety")
	}
	if strings.TrimSpace(unknown.RedactionNote()) == "" {
		t.Error("an unlisted surface dropped redaction without saying why")
	}
	if unknown.Label() != string(unknown) {
		t.Errorf("label = %q, want the identifier itself", unknown.Label())
	}
}
