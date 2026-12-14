package api

import "testing"

func TestCodeScanStatusPartition(t *testing.T) {
	statuses := []CodeScanStatus{
		CodeScanStatusPending,
		CodeScanStatusRunning,
		CodeScanStatusComplete,
		CodeScanStatusFailed,
		CodeScanStatusTimedOut,
		CodeScanStatusCanceled,
		CodeScanStatusSuperseded,
	}
	for _, status := range statuses {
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
