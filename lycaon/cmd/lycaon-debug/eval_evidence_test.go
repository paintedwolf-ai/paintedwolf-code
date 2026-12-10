package main

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/eval/episode"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// closedLedger seeds one root session in a ledger named unlike the engine's
// default store, so the commands read only the ledger they are given.
func closedLedger(t *testing.T) string {
	t.Helper()
	ledger := filepath.Join(t.TempDir(), "ledger.db")
	database := testdbfixture.OpenPath(t, ledger)
	testdbseed.InsertSession(t, database, "root", testdbseed.DefaultProjectID)
	_, err := database.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
	testutil.FailErr(t, "checkpoint ledger", err)
	return ledger
}

func TestLedgerCommandsReadTheNamedLedger(t *testing.T) {
	ledger := closedLedger(t)
	out, err := captureStdout(t, func() error { return runEval([]string{"evidence", "--ledger", ledger, "--session", "root"}) })
	testutil.FailErr(t, "export evidence", err)
	var facts episode.Evidence
	testutil.FailErr(t, "decode evidence", json.Unmarshal([]byte(out), &facts))
	if facts.Version != episode.Version || facts.RootSessionID != "root" || facts.ProjectID != testdbseed.DefaultProjectID {
		t.Fatalf("evidence = %+v", facts)
	}
	out, err = captureStdout(t, func() error { return runEval([]string{"cost", "--ledger", ledger}) })
	testutil.FailErr(t, "export cost", err)
	var cost episode.CostLedger
	testutil.FailErr(t, "decode cost", json.Unmarshal([]byte(out), &cost))
	if cost.Version != 1 {
		t.Fatalf("cost = %+v", cost)
	}
}

func TestLedgerCommandsRefuseAMissingOrAbsentLedger(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "ledger.db")
	for _, args := range [][]string{
		{"evidence", "--session", "root"},
		{"evidence", "--ledger", absent},
		{"evidence", "--ledger", absent, "--session", "root"},
		{"evidence", "--ledger", closedLedger(t), "--session", "missing"},
		{"evidence", "--undefined"},
		{"cost"},
		{"cost", "--ledger", absent},
		{"cost", "--undefined"},
	} {
		if _, err := captureStdout(t, func() error { return runEval(args) }); err == nil {
			t.Fatalf("%v was accepted", args)
		}
	}
}
