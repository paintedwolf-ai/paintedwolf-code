package hostzone

import (
	"os"
	"path/filepath"
	"testing"
	"time"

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
	// A copied zone file does not say which zone it is, and that is not UTC.
	if got := linkedZone(zone); got != "Asia/Kathmandu" {
		t.Errorf("zone file inside the database = %q, want its own name", got)
	}
	copied := filepath.Join(dir, "copied")
	testutil.FailErr(t, "copy zone file", os.WriteFile(copied, nil, 0o600))
	if got := linkedZone(copied); got != "" {
		t.Errorf("copied zone file = %q, want no name", got)
	}
}

func TestResolveKeepsHostLocalZoneWhenUnnamed(t *testing.T) {
	dir := t.TempDir()
	zone := filepath.Join(dir, "zoneinfo", "Asia", "Kathmandu")
	testutil.FailErr(t, "create zone directory", os.MkdirAll(filepath.Dir(zone), 0o700))
	testutil.FailErr(t, "write zone file", os.WriteFile(zone, nil, 0o600))
	link := filepath.Join(dir, "localtime")
	testutil.FailErr(t, "link local time", os.Symlink(zone, link))
	copied := filepath.Join(dir, "copied")
	testutil.FailErr(t, "copy zone file", os.WriteFile(copied, nil, 0o600))
	absent := filepath.Join(dir, "absent")

	if got := resolveWith("", func() string { return linkedZone(link) }); got != "Asia/Kathmandu" {
		t.Errorf("linked localtime = %q, want Asia/Kathmandu", got)
	}
	if got := resolveWith("", func() string { return linkedZone(absent) }); got != "UTC" {
		t.Errorf("absent localtime = %q, want UTC", got)
	}
	got := resolveWith("", func() string { return linkedZone(copied) })
	if got != "Local" {
		t.Fatalf("copied localtime = %q, want Local", got)
	}
	loc, err := time.LoadLocation(got)
	if err != nil {
		t.Fatalf("time.LoadLocation(%q): %v", got, err)
	}
	if loc != time.Local {
		t.Errorf("time.LoadLocation(%q) = %v, want time.Local", got, loc)
	}
	if got := resolveWith("local", func() string { return linkedZone(copied) }); got != "Local" {
		t.Errorf("explicit Local on copied localtime = %q, want Local", got)
	}
	if got := resolveWith("America/New_York", func() string { return linkedZone(copied) }); got != "America/New_York" {
		t.Errorf("explicit IANA zone = %q, want America/New_York", got)
	}
}
