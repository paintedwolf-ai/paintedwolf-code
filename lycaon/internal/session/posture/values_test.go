package posture

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestPostureValidationMatchesAllSessionPostures(t *testing.T) {
	all := AllSessionPostures()
	if len(all) == 0 {
		t.Fatal("AllSessionPostures returned empty slice")
	}
	for _, p := range all {
		if !Valid(p) {
			t.Errorf("Valid(%q) = false, want true", p)
		}
		if !ValidSessionPosture(" " + string(p) + " ") {
			t.Errorf("ValidSessionPosture(%q) = false, want true", p)
		}
	}
	for _, bad := range []api.SessionPosture{"", "bogus", " " + all[0] + " "} {
		if Valid(bad) {
			t.Errorf("Valid(%q) = true, want false", bad)
		}
	}
	if ValidSessionPosture("bogus") || ValidSessionPosture("") {
		t.Error("ValidSessionPosture accepted invalid posture")
	}
}
