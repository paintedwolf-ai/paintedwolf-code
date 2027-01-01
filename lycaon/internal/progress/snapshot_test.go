package progress

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRequestSnapshotContainsNoRowUUIDsOrRevisionHashes(t *testing.T) {
	var rows []Row
	label := strings.Repeat("x", MaxLabelRunes)
	for i := 0; i < MaxAuthorProgressRows; i++ {
		rows = append(rows, Row{ID: "p1", State: ProgressStatePending, Label: label})
	}
	snap := NewSnapshot(uuid.NewString(), rows...)
	snap.Reconciliation = &Reconciliation{
		Jobs:        []string{"job-secret-1", "job-secret-2"},
		Settled:     []string{"`scout` (repo-researcher): survey"},
		Unaccounted: []UnaccountedResult{{Handle: "scout#1", Worker: "scout", Summary: "survey"}},
	}
	view, err := ForRequest("session-scope", snap)
	testutil.FailErr(t, "request snapshot", err)
	raw, err := json.Marshal(view)
	testutil.FailErr(t, "marshal request snapshot", err)

	hex64 := regexp.MustCompile(`[0-9a-f]{64}`)
	uuidPattern := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	if hex64.Match(raw) || uuidPattern.Match(raw) || bytes.Contains(raw, []byte("job-secret")) {
		t.Fatalf("request snapshot leaked internal hash/UUID/job: %s", raw)
	}
	const maxSnapshotPromptBytes = 8192
	if len(raw) > maxSnapshotPromptBytes {
		t.Fatalf("serialized request snapshot size = %d, exceeds %d", len(raw), maxSnapshotPromptBytes)
	}
}

func TestProgressSummarySeparatesTerminalAndCompleted(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []Row
		want Summary
	}{
		{"empty", nil, Summary{}},
		{"partial", []Row{{ID: "p1", State: "done", Label: "Build"}, {ID: "p2", State: "pending", Label: "Verify"}}, Summary{Pending: 1, Completed: 1}},
		{"complete", []Row{{ID: "p1", State: "done", Label: "Build"}, {ID: "p2", State: "done", Label: "Verify"}}, Summary{Completed: 2, AllRequiredItemsTerminal: true, AllRequiredItemsCompleted: true}},
		{"not pursued", []Row{{ID: "p1", State: "done", Label: "Build"}, {ID: "p2", State: "na", Label: "Verify"}}, Summary{Completed: 1, NotPursued: 1, AllRequiredItemsTerminal: true}},
		{"optional only", []Row{{ID: "p1", State: "optional", Label: "Later"}}, Summary{Optional: 1, AllRequiredItemsTerminal: true}},
		{"optional remaining", []Row{{ID: "p1", State: "done", Label: "Build"}, {ID: "p2", State: "optional", Label: "Later"}}, Summary{Completed: 1, Optional: 1, AllRequiredItemsTerminal: true, AllRequiredItemsCompleted: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view, err := ForRequest("session", NewSnapshot("run", tc.rows...))
			testutil.FailErr(t, "request snapshot", err)
			if view.Summary != tc.want || AllTerminal(tc.rows) != tc.want.AllRequiredItemsTerminal {
				t.Fatalf("summary = %+v, want %+v", view.Summary, tc.want)
			}
		})
	}
}
