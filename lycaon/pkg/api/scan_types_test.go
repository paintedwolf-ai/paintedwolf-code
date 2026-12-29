package api

import (
	"encoding/json"
	"testing"
)

func TestCodeScanStatusPartition(t *testing.T) {
	for _, status := range AllCodeScanStatusValues() {
		active := status.IsActive()
		terminal := status.IsTerminal()
		if active == terminal {
			t.Errorf("CodeScanStatus(%q): active=%v terminal=%v, want disjoint partition", status, active, terminal)
		}
	}
	unknown := CodeScanStatus("unknown")
	if unknown.IsActive() || unknown.IsTerminal() {
		t.Errorf("unknown CodeScanStatus: active=%v terminal=%v, want both false", unknown.IsActive(), unknown.IsTerminal())
	}
}

func TestCodeScanJSONEmitsZeroFindingsStored(t *testing.T) {
	scan := CodeScan{
		ID:             "scan-all-hidden",
		Categories:     []ScanCategory{ScanCategorySAST},
		Status:         CodeScanStatusComplete,
		FindingsCount:  10,
		FindingsStored: 0,
	}
	raw, err := json.Marshal(scan)
	if err != nil {
		t.Fatalf("marshal CodeScan: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal CodeScan JSON: %v", err)
	}
	stored, present := payload["findings_stored"]
	if !present {
		t.Fatalf("findings_stored omitted from completed CodeScan JSON: %s", string(raw))
	}
	if stored != float64(0) {
		t.Fatalf("findings_stored = %v, want 0", stored)
	}
	if payload["findings_count"] != float64(10) {
		t.Fatalf("findings_count = %v, want 10", payload["findings_count"])
	}
}
