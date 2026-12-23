package exec

import (
	"reflect"
	"testing"
)

func TestOverlayProcessEnvBoundsAndReplacement(t *testing.T) {
	t.Parallel()

	// Negative: malformed base entries without '=' are stripped and overridden keys are not duplicated.
	base := []string{"NO_EQUALS_ENTRY", "PATH=/old", "LANG=C"}
	overrides := []string{"PATH=/confined/bin", "EXTRA=ok"}
	got := overlayProcessEnv(base, overrides)
	want := []string{"LANG=C", "PATH=/confined/bin", "EXTRA=ok"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("overlayProcessEnv = %v, want %v", got, want)
	}

	// Positive control: empty overrides preserves base unchanged.
	unchanged := overlayProcessEnv([]string{"A=1"}, nil)
	if !reflect.DeepEqual(unchanged, []string{"A=1"}) {
		t.Fatalf("overlayProcessEnv(nil) = %v, want [A=1]", unchanged)
	}
}
