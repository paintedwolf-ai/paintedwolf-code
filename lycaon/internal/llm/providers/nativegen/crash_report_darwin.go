package nativegen

import (
	"encoding/json"
	"io"
	"os"
	"time"

	"github.com/google/uuid"
)

func crashIncident(path, name string, pid int, exited time.Time) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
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
