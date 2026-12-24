package settings_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScanScopeAdmissionSurvivesSettingsReload(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "scanners.yaml")
	store, err := settings.NewSecurityScannersStoreAt(path)
	testutil.FailErr(t, "open scanner settings", err)
	fallback := store.Effective().LandedChangeScope
	if _, present := store.OverlayLandedChangeScope(); present {
		t.Fatal("bundled default appeared as user selection")
	}
	check := func(raw string, want api.LandedChangeScope, accepted bool) {
		t.Helper()
		if valid := settings.ValidateLandedChangeScope(raw) == ""; valid != accepted {
			t.Fatalf("validator accepts %q: %t, want %t", raw, valid, accepted)
		}
		testutil.FailErr(t, "write overlay", store.UpdateGlobal(testutil.SetTo(settings.SecurityScannersUserOverlay{LandedChangeScope: &raw})))
		reopened, err := settings.NewSecurityScannersStoreAt(path)
		testutil.FailErr(t, "reload overlay", err)
		for _, current := range []*settings.SecurityScannersStore{store, reopened} {
			selected, present := current.OverlayLandedChangeScope()
			if present != accepted || (present && selected != want) || (!present && selected != "") {
				t.Errorf("overlay %q yielded %q present=%t", raw, selected, present)
			}
			if got := current.Effective().LandedChangeScope; got != want {
				t.Errorf("effective scope for %q = %q, want %q", raw, got, want)
			}
		}
	}
	for _, scope := range api.AllLandedChangeScopeValues() {
		check(" "+string(scope)+" ", scope, true)
	}
	for _, invalid := range []string{"", " ", "undeclared"} {
		check(invalid, fallback, false)
	}
}
