// Package mounttest serves tests that use the system's own mount.
package mounttest

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Require turns on confinement, which a mounted view requires, and skips on a host with no
// way to mount a view. Any other failure to mount is left for the test to report.
func Require(t testing.TB, selector *adapter.Selector) {
	t.Helper()
	admissiontest.Enable(t)
	testutil.RequireConfinement(t, confine.Available())
	_, err := selector.Choose(t.Context(), adapter.ChooseRequest{
		Probe:  adapter.ProbeConfig{RuntimeDir: t.TempDir()},
		Grants: []adapter.RootGrant{{RootID: "probe", Label: "probe", SourcePath: t.TempDir(), IsPrimary: true}},
	})
	var adapterErr *adapter.AdapterError
	if !errors.As(err, &adapterErr) {
		return
	}
	switch adapterErr.ReasonCode {
	case adapter.ReasonFUSEDeviceUnavailable, adapter.ReasonFUSEHelperUnavailable, adapter.ReasonUnsupportedPlatform:
		t.Skipf("this host cannot mount a view: %s", adapterErr.ReasonCode)
	default:
	}
}
