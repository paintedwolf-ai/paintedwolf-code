package guidancetestsetup_test

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/processfixture"
)

func TestGuidanceStartupOutsideCheckout(t *testing.T) {
	if !processfixture.Startup(t, func() {
		t.Chdir(t.TempDir())
		t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	}) {
		return
	}

	guidancetestsetup.Install()
	_, err := guidance.RenderTodayLine(t.Context(), time.Unix(0, 0), "")
	testutil.FailErr(t, "render bundled utility in child", err)
	if _, err := guidance.RenderGuidance(t.Context(), guidance.UtilityTodayLineRef, nil); err == nil {
		t.Fatal("structural guidance accepted a utility reference")
	}
}
