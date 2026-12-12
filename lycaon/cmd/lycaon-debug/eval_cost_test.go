package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/eval/episode"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// closedLedger seeds one root session in a ledger named unlike the engine's
// default store, so the command reads only the ledger it is given.
func closedLedger(t *testing.T) string {
	t.Helper()
	ledger := filepath.Join(t.TempDir(), "ledger.db")
	database := testdbfixture.OpenPath(t, ledger)
	testdbseed.InsertSession(t, database, "root", testdbseed.DefaultProjectID)
	_, err := database.ExecContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
	testutil.FailErr(t, "checkpoint ledger", err)
	return ledger
}

func TestEvalCostReadsTheNamedLedger(t *testing.T) {
	ledger := closedLedger(t)
	out, err := captureStdout(t, func() error { return runEval([]string{"cost", "--ledger", ledger}) })
	testutil.FailErr(t, "export cost", err)
	var cost episode.CostLedger
	testutil.FailErr(t, "decode cost", json.Unmarshal([]byte(out), &cost))
	if cost.Version != 1 {
		t.Fatalf("cost = %+v", cost)
	}
}

func TestEvalCostRefusesAMissingOrAbsentLedgerAndRemovedEvidenceCLI(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "ledger.db")
	for _, args := range [][]string{
		{"cost"},
		{"cost", "--ledger", absent},
		{"cost", "--undefined"},
	} {
		if _, err := captureStdout(t, func() error { return runEval(args) }); err == nil {
			t.Fatalf("%v was accepted", args)
		}
	}
	_, err := captureStdout(t, func() error {
		return runEval([]string{"evidence", "--ledger", closedLedger(t), "--session", "root"})
	})
	if err == nil || !strings.Contains(err.Error(), `unknown eval subcommand "evidence"`) {
		t.Fatalf("removed eval evidence CLI error = %v", err)
	}
}
