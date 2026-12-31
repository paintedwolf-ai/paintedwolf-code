//go:build !linux

package credentialstore

import (
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSingleCustodianPlatformsReportTheirCustody(t *testing.T) {
	report, err := describeCustody("/cfg/credential-vault.age")
	testutil.FailErr(t, "describe", err)
	wantMode := CustodyUnavailable
	if runtime.GOOS == "darwin" {
		wantMode = CustodyKeychain
	}
	if report.Mode != wantMode || report.ServiceVerified {
		t.Fatalf("report = %+v, want Mode=%q ServiceVerified=false", report, wantMode)
	}
}
