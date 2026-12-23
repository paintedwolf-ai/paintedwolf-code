package confine_test

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
)

func TestHelperArgvNeverReachesTestBody(t *testing.T) {
	if confine.IsHelperInvocation(os.Args) {
		t.Fatal("helper argv reached the test body")
	}
}

func TestCommandRefusesNestedHelper(t *testing.T) {
	orig := os.Args
	t.Cleanup(func() { os.Args = orig })
	os.Args = []string{"self", "__confine-exec", "--profile-fd", "3", "--", "/bin/echo"}
	_, _, err := confinetest.Command(context.Background(), "self", "/bin/echo", nil, confine.Confinement{
		Roots: []string{t.TempDir()},
	})
	if !errors.Is(err, confine.ErrNestedHelper) {
		t.Fatalf("nested helper wrap: %v", err)
	}
}

func TestOverlayEnvBoundsAndReplacement(t *testing.T) {
	t.Parallel()

	// Negative: malformed base entries without '=' are dropped and duplicate keys are replaced rather than duplicated.
	base := []string{"MALFORMED_NO_EQUALS", "HTTP_PROXY=http://attacker:8080", "KEEP=1"}
	overrides := []string{"HTTP_PROXY=http://127.0.0.1:9999", "NEW=2"}
	got := confine.OverlayEnv(base, overrides)
	want := []string{"KEEP=1", "HTTP_PROXY=http://127.0.0.1:9999", "NEW=2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OverlayEnv = %v, want %v", got, want)
	}
	if len(got) > len(base)+len(overrides) {
		t.Fatalf("OverlayEnv grew past input sum: len=%d", len(got))
	}

	// Positive control: empty overrides returns base unchanged.
	unchanged := confine.OverlayEnv([]string{"A=1", "B=2"}, nil)
	if !reflect.DeepEqual(unchanged, []string{"A=1", "B=2"}) {
		t.Fatalf("OverlayEnv(nil) = %v, want [A=1 B=2]", unchanged)
	}
}
