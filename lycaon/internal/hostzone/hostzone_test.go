package hostzone

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLinkedZoneNamesTheZoneTheHostPointsAt(t *testing.T) {
	dir := t.TempDir()
	zone := filepath.Join(dir, "zoneinfo", "Asia", "Kathmandu")
	testutil.FailErr(t, "create zone directory", os.MkdirAll(filepath.Dir(zone), 0o700))
	testutil.FailErr(t, "write zone file", os.WriteFile(zone, nil, 0o600))
	link := filepath.Join(dir, "localtime")
	testutil.FailErr(t, "link local time", os.Symlink(zone, link))
	if got := linkedZone(link); got != "Asia/Kathmandu" {
		t.Errorf("linked zone = %q, want Asia/Kathmandu", got)
	}
	if got := linkedZone(filepath.Join(dir, "absent")); got != "UTC" {
		t.Errorf("zone without a link = %q, want UTC", got)
	}
}
