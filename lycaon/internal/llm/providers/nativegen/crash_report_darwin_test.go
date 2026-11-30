package nativegen

import (
	"github.com/lycaon/lycaon/internal/testutil"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCrashIncidentCorrelatesChildAndCaptureTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nativegen.ips")
	const id = "229c196b-b6a5-4af4-a797-6354888e99a6"
	data := `{"app_name":"nativegen","incident_id":"229c196b-b6a5-4af4-a797-6354888e99a6"}
{"uptime":150000,"captureTime":"2026-11-30 06:30:05.7162 -0800","pid":124}`
	testutil.FailErr(t, "write crash report fixture", os.WriteFile(path, []byte(data), 0o600))
	when := time.Date(2026, 11, 30, 14, 30, 6, 0, time.UTC)
	if got := crashIncident(path, "nativegen", 124, when); got != id {
		t.Fatalf("matching incident = %q", got)
	}
	if crashIncident(path, "nativegen", 123, when) != "" || crashIncident(path, "other", 124, when) != "" || crashIncident(path, "nativegen", 124, when.Add(time.Hour)) != "" {
		t.Fatal("attributed an unrelated report")
	}
}
