package shellcontract_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/clientnotice"
	"github.com/lycaon/lycaon/internal/shellcontract"
)

func TestStartupFailureCodesMatchClientNoticeCatalog(t *testing.T) {
	cat, err := clientnotice.Load()
	if err != nil {
		t.Fatalf("load client notices: %v", err)
	}
	startFailures := make(map[string]bool)
	for _, notice := range cat.Notices {
		if notice.StartFailure != nil {
			startFailures[notice.Kind] = true
		}
	}

	codes := shellcontract.Values.StartupFailureCodes
	all := codes.All()
	if len(all) != 7 {
		t.Fatalf("got %d startup failure codes, want 7", len(all))
	}
	seen := make(map[string]bool, len(all))
	for _, code := range all {
		if code == "" {
			t.Fatal("empty startup failure code in shellcontract")
		}
		if seen[code] {
			t.Fatalf("duplicate startup failure code %q in shellcontract", code)
		}
		seen[code] = true
		if code == codes.BuildFailed {
			continue
		}
		if !startFailures[code] {
			t.Errorf("engine startup failure code %q is missing start_failure notice in client-notices catalog", code)
		}
	}
}
