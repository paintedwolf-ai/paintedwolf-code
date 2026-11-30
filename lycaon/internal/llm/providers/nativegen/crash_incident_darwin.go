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
			for _, entry := range entries {
				if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), name+"-") || filepath.Ext(entry.Name()) != ".ips" {
					continue
				}
				info, err := entry.Info()
				if err != nil || info.ModTime().Before(exited.Add(-time.Minute)) {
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
