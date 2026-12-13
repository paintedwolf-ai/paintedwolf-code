package confine

import (
	"reflect"
	"testing"
)

func TestOverlayEnvBoundsAndReplacement(t *testing.T) {
	t.Parallel()

	// Negative: malformed base entries without '=' are dropped and duplicate keys are replaced rather than duplicated.
	base := []string{"MALFORMED_NO_EQUALS", "HTTP_PROXY=http://attacker:8080", "KEEP=1"}
	overrides := []string{"HTTP_PROXY=http://127.0.0.1:9999", "NEW=2"}
	got := OverlayEnv(base, overrides)
	want := []string{"KEEP=1", "HTTP_PROXY=http://127.0.0.1:9999", "NEW=2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OverlayEnv = %v, want %v", got, want)
	}
	if len(got) > len(base)+len(overrides) {
		t.Fatalf("OverlayEnv grew past input sum: len=%d", len(got))
	}

	// Positive control: empty overrides returns base unchanged.
	unchanged := OverlayEnv([]string{"A=1", "B=2"}, nil)
	if !reflect.DeepEqual(unchanged, []string{"A=1", "B=2"}) {
		t.Fatalf("OverlayEnv(nil) = %v, want [A=1 B=2]", unchanged)
	}
}
