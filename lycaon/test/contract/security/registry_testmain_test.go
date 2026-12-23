package contract

import (
	"os"
	"testing"

	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestMain(m *testing.M) {
	contractcheck.Setup()
	// Block refusals render their guidance.
	guidancetestsetup.Install()
	// Some contracts here build a whole host.
	wiring.PrepareHostProcess()
	os.Exit(m.Run())
}
