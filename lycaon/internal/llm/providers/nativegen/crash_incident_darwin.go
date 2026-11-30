//go:build darwin

package nativegen

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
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

func crashIncident(path, name string, pid int, exited time.Time) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	// The identifying fields precede the large stack and memory dumps.
	decoder := json.NewDecoder(io.LimitReader(file, 64<<10))
	var header struct {
		Name     string `json:"app_name"`
		Incident string `json:"incident_id"`
	}
	if decoder.Decode(&header) != nil || header.Name != name {
		return ""
	}
	id, err := uuid.Parse(header.Incident)
	if err != nil {
		return ""
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return ""
	}
	var process int
	var captureTime string
	for decoder.More() && (process == 0 || captureTime == "") {
		key, err := decoder.Token()
		if err != nil {
			return ""
		}
		switch key {
		case "pid":
			err = decoder.Decode(&process)
		case "captureTime":
			err = decoder.Decode(&captureTime)
		default:
			var skip json.RawMessage
			err = decoder.Decode(&skip)
		}
		if err != nil {
			return ""
		}
	}
	when, err := time.Parse("2006-01-02 15:04:05 -0700", captureTime)
	if process != pid || err != nil || when.Before(exited.Add(-time.Minute)) || when.After(exited.Add(time.Minute)) {
		return ""
	}
	return id.String()
}
