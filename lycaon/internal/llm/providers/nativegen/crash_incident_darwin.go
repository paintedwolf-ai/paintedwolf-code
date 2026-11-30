//go:build darwin

package nativegen

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// macOS writes reports asynchronously. Match the child's PID, executable and
// capture time before recording a public incident identifier.
func recordCrashIncident(binary string, pid int, revision, phase string, exited time.Time) {
	name := filepath.Base(binary)
	dirs := []string{"/Library/Logs/DiagnosticReports"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, "Library", "Logs", "DiagnosticReports"))
	}
	for _, delay := range []time.Duration{time.Second, 3 * time.Second, 8 * time.Second} {
		time.Sleep(delay)
		for _, dir := range dirs {
			entries, _ := os.ReadDir(dir)
			for i := len(entries) - 1; i >= 0; i-- {
				entry := entries[i]
				if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), name+"-") || filepath.Ext(entry.Name()) != ".ips" {
					continue
				}
				// Apple's report filename includes the local capture date. Check both
				// sides of midnight before correlating the report's captureTime.
				day := strings.TrimPrefix(entry.Name(), name+"-")
				if !strings.HasPrefix(day, exited.Add(-time.Minute).Format("2006-01-02")) && !strings.HasPrefix(day, exited.Add(time.Minute).Format("2006-01-02")) {
					continue
				}
				if id := crashIncident(filepath.Join(dir, entry.Name()), name, pid, exited); id != "" {
					slog.Warn("native generation OS crash report", "incident_id", id, "pid", pid, "revision", revision, "phase", phase)
					return
				}
			}
		}
	}
}
