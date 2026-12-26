//go:build unix

package adaptertest

import (
	"os"
	"testing"
)

func TestProbeWithoutDescriptorsSweepsOpenLimits(t *testing.T) {
	t.Setenv("PAINTEDWOLF_TEST_STARTUP_CASE", t.Name())
	calls := 0
	ProbeWithoutDescriptors(t, func() error {
		calls++
		f, err := os.Open(os.DevNull)
		if err != nil {
			return err
		}
		_ = f.Close()
		return nil
	}, func(error) {})
	if calls < 2 {
		t.Fatalf("expected sweep to invoke probe multiple times, got %d", calls)
	}
}
