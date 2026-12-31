package definition

import (
	"strings"
	"testing"
)

func TestParseClaimStatusesRefusesCaseInsensitiveDuplicates(t *testing.T) {
	_, err := parseClaimStatuses("review", map[string]string{
		"Ready": "held",
		"ready": "open",
	})
	if err == nil {
		t.Fatal("expected case-insensitive duplicate claim_statuses to be refused")
	}
	if !strings.Contains(err.Error(), "Ready") || !strings.Contains(err.Error(), "ready") {
		t.Fatalf("error %q must name both duplicate spellings", err.Error())
	}
}
