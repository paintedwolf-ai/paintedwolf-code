package commands

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A change of the chat's own plan proves nothing about the work, so piping it
// into verify records no check. The change stands, and a check beside it counts.
func TestAPlanChangeIsNoCheck(t *testing.T) {
	p := newProgramHost(t)
	const (
		tick = `sqlite3 "$db/records.db" "UPDATE plan SET state='done' WHERE id IN (1,2,3)"`
		read = `sqlite3 "$db/records.db" "SELECT count(*) FROM plan WHERE state = 'done'"`
	)
	for _, c := range []struct {
		name, program, checked string
	}{
		{"a change alone", tick + " | verify", ""},
		{"a change in a here-document", "sqlite3 \"$db/records.db\" <<'SQL' | verify\nUPDATE plan SET state='done' WHERE id = 1;\nSQL\n", ""},
		{"a check beside it", tick + " | verify; printf ok | verify", "printf ok"},
		{"an interpreter that reads its program", tick + "; python3 - <<'PY' | verify\nprint('ok')\nPY\n", "python3 - <<'PY'\nprint('ok')\nPY"},
		{"a job beside it", "{ printf ok & " + tick + "; wait; } | verify", "{ printf ok & " + tick + "; wait; }"},
		{"a read", tick + "; " + read + " | verify", read},
		{"a change and a read", "{ " + tick + "; " + read + "; } | verify", "{ " + tick + "; " + read + "; }"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := p.withClient(t, programModel(map[string]any{"command": c.program}), wire.CreateSessionRequest{}, "")
			s.coordinates(t)
			s.h.SeedProgress(t, t.Context(), s.session)
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))
			if got := s.plan(t); len(got) != 1 || got[0] != "p1 done wiring test plan" {
				t.Errorf("plan %v", got)
			}
			got := s.outcome(t, "program-1")
			if got.Status != 0 || got.Verification == nil || got.Verification.OnlyChangedRecords != (c.checked == "") {
				t.Errorf("status %d, verification %+v", got.Status, got.Verification)
			}
			runs, err := s.h.Sessions.Manager.Verification.WorkerSourceRuns(t.Context(), s.session)
			testutil.FailErr(t, "read recorded runs", err)
			var checked []string
			for _, run := range runs {
				if run.IsCheck {
					checked = append(checked, run.Command)
				}
				if run.IsCheck && run.Verdict != string(evidence.GateVerdictPassed) {
					t.Errorf("recorded run %+v", run)
				}
			}
			if strings.Join(checked, ";;") != c.checked {
				t.Errorf("recorded the checks %q, want %q", checked, c.checked)
			}
		})
	}
}

// Where only records were to change, the recorded run is the program's own.
func TestARecordChangeKeepsItsOwnStatusUnderVerify(t *testing.T) {
	p := newProgramHost(t)
	for _, c := range []struct {
		name, statement string
		failed          bool
	}{
		{"an update", "UPDATE plan SET state='done' WHERE id = 1", false},
		{"a failed update", "UPDATE plan SET state='no such state' WHERE id = 1", true},
		{"a failed insert", "INSERT INTO plan (title, state) VALUES ('more', 'no such state')", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			program := `sqlite3 "$db/records.db" "` + c.statement + `" | verify`
			s := p.withClient(t, programModel(map[string]any{"command": program}), wire.CreateSessionRequest{}, "")
			s.coordinates(t)
			s.h.SeedProgress(t, t.Context(), s.session)
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))
			got := s.outcome(t, "program-1")
			if (got.Status != 0) != c.failed {
				t.Fatalf("status %d: %s", got.Status, got.Stderr)
			}
			runs, err := s.h.Sessions.Manager.Verification.WorkerSourceRuns(t.Context(), s.session)
			testutil.FailErr(t, "read recorded runs", err)
			verdict := evidence.GateVerdictPassed
			if c.failed {
				verdict = evidence.GateVerdictFailed
			}
			if len(runs) != 1 || runs[0].IsCheck || runs[0].Command != program || runs[0].Verdict != string(verdict) {
				t.Errorf("program status %d, recorded %+v", got.Status, runs)
			}
			session, err := s.h.Store.Sessions.Get(t.Context(), s.session)
			testutil.FailErr(t, "read the session", err)
			records, err := s.h.Sessions.Manager.Verification.ReadSourceRecords(t.Context(), session)
			testutil.FailErr(t, "read the stored run", err)
			if len(records) != 1 || fmt.Sprint(records[0].Artifacts["exit_code"]) != strconv.Itoa(got.Status) {
				t.Errorf("program status %d, stored %+v", got.Status, records)
			}
			if got.Verification == nil || !got.Verification.OnlyChangedRecords {
				t.Errorf("verification %+v", got.Verification)
			}
		})
	}
}
