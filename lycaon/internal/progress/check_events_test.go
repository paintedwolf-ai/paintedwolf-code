package progress

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func newCheck(session, item string, number uint64) *VerificationRecord {
	return &VerificationRecord{
		CheckID: number, DeclaredAt: time.Date(2026, 12, 23, 10, 0, 0, 123456789, time.UTC), Decision: undecidedCheck,
		Objective: VerificationObjective{
			SessionID: session, TurnID: "turn-1", ItemID: item,
			Artifact:  VerificationArtifact{Kind: VerificationArtifactSourceTree, Identity: "root", Version: "v1"},
			Predicate: VerificationPredicate{Kind: VerificationPredicateExitStatus, Selector: "unit", Expected: "0"},
		},
	}
}

// observed returns check after one more attempt, decided as the host decides it.
func observed(check *VerificationRecord, receipt, exit string, artifact VerificationArtifact) *VerificationRecord {
	next := *check
	observation := VerificationObservation{
		CheckID:   check.CheckID,
		ReceiptID: receipt, Objective: check.Objective, Method: VerificationMethodChildExit, Selector: "unit",
		Observed: exit, Executed: exit != "",
	}
	if exit == "" {
		observation.RefusalCode = "CAPABILITY_REFUSED"
	}
	decision := check.Objective.Evaluate(artifact, observation)
	next.History = append(slices.Clone(check.History), VerificationAttempt{Observation: observation, Decision: decision})
	next.Decision = decision
	return &next
}

func inTx(t *testing.T, store *db.Store, run func(context.Context, *sql.Tx) error) error {
	t.Helper()
	return db.InTx(t.Context(), store, nil, nil, func(_ *db.Queries, tx *sql.Tx) error { return run(t.Context(), tx) })
}

func writeCheckEvents(t *testing.T, store *db.Store, next uint64, checks ...*VerificationRecord) error {
	t.Helper()
	return inTx(t, store, func(ctx context.Context, tx *sql.Tx) error {
		for _, check := range checks {
			if err := WriteCheckTx(ctx, tx, check, next); err != nil {
				return err
			}
		}
		return nil
	})
}

func readChecks(t *testing.T, store *db.Store, session string) []Check {
	t.Helper()
	checks, err := ChecksTx(t.Context(), store, session)
	testutil.FailErr(t, "read checks of "+session, err)
	return checks
}

// asWritten drops what only the store knows, so a record read back can be
// compared with the one written.
func asWritten(check Check) VerificationRecord {
	record := *check.Record
	record.appliedSeq, record.History = 0, slices.Clone(record.History)
	for i := range record.History {
		record.History[i].verificationID, record.History[i].RecordedAt = "", time.Time{}
	}
	return record
}

// Every order of declaring, replacing, deciding and giving up a check reads back
// as it was written, each check with its own decisions only. A check and the one
// that replaces it can be first written together. The store is reopened before the
// comparison.
func TestChecksReadBackAsWrittenInEveryOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checks.db")
	store := testdbfixture.OpenPath(t, path)
	steps := []struct {
		name  string
		apply func(check *VerificationRecord, receipt string) *VerificationRecord
	}{
		{"pass", func(c *VerificationRecord, r string) *VerificationRecord {
			return observed(c, r, "0", c.Objective.Artifact)
		}},
		{"fail", func(c *VerificationRecord, r string) *VerificationRecord {
			return observed(c, r, "1", c.Objective.Artifact)
		}},
		{"refuse", func(c *VerificationRecord, r string) *VerificationRecord {
			return observed(c, r, "", c.Objective.Artifact)
		}},
		{"pass on a changed tree", func(c *VerificationRecord, r string) *VerificationRecord {
			return observed(c, r, "0", VerificationArtifact{Kind: VerificationArtifactSourceTree, Identity: "root", Version: "changed"})
		}},
		{"give up", func(c *VerificationRecord, _ string) *VerificationRecord {
			row := Row{Verification: c}
			if c.Decision.Status == api.VerificationDecisionUnverified {
				next := *c
				next.Decision = skippedCheck
				row.Verification = &next
			}
			return row.Verification
		}},
	}
	const length = 3
	// Each digit of an order picks a step and which of two checks it is for. The
	// second check replaces the first when it is first picked.
	choices := 2 * len(steps)
	orders := 1
	for range length {
		orders *= choices
	}
	for order := range orders {
		testdbseed.InsertSession(t, store, fmt.Sprintf("s%d", order), testdbseed.DefaultProjectID)
	}
	want := map[string][]*VerificationRecord{}
	testutil.FailErr(t, "write every order", inTx(t, store, func(ctx context.Context, tx *sql.Tx) error {
		for order := range orders {
			session := fmt.Sprintf("s%d", order)
			checks := []*VerificationRecord{newCheck(session, "p1", 1)}
			for i, rest := 0, order; i < length; i, rest = i+1, rest/choices {
				at := rest % 2
				if at == len(checks) {
					checks = append(checks, newCheck(session, "p1", 2))
				}
				checks[at] = steps[rest%choices/2].apply(checks[at], fmt.Sprintf("r%d", i))
				for _, check := range checks {
					if err := WriteCheckTx(ctx, tx, check, check.CheckID+1); err != nil {
						return fmt.Errorf("order %d step %d: %w", order, i, err)
					}
				}
			}
			want[session] = checks
		}
		return nil
	}))
	testutil.FailErr(t, "close store", store.Close())
	store = testdbfixture.OpenPath(t, path)
	for session, checks := range want {
		got := readChecks(t, store, session)
		if len(got) != len(checks) {
			t.Fatalf("%s: read %d checks, want %d", session, len(got), len(checks))
		}
		for i, check := range got {
			if record := asWritten(check); !reflect.DeepEqual(&record, checks[i]) {
				t.Fatalf("%s: check %d = %+v, want %+v", session, i+1, record, checks[i])
			}
			replaced := uint64(0)
			if i+1 < len(checks) {
				replaced = checks[i+1].CheckID
			}
			if check.SupersededBy != replaced || check.ItemID != "p1" {
				t.Fatalf("%s: check %d of %s superseded by %d, want %d", session, i+1, check.ItemID, check.SupersededBy, replaced)
			}
		}
	}
}

// A decision needs a new attempt of its own check that made it, and a recorded
// check only grows.
func TestCheckWritesRefuseWhatTheEvidenceDoesNotSupport(t *testing.T) {
	store := testdbfixture.Open(t, "checks.db")
	testdbseed.InsertSession(t, store, "s", testdbseed.DefaultProjectID)
	first := newCheck("s", "p1", 1)
	passed := observed(first, "r1", "0", first.Objective.Artifact)
	failed := observed(passed, "r2", "1", first.Objective.Artifact)
	second := newCheck("s", "p1", 2)
	testutil.FailErr(t, "record first check", writeCheckEvents(t, store, 2, first, passed, failed))
	testutil.FailErr(t, "replace first check", writeCheckEvents(t, store, 3, second))

	edit := func(of *VerificationRecord, change func(*VerificationRecord)) *VerificationRecord {
		next := *of
		next.History = slices.Clone(of.History)
		change(&next)
		return &next
	}
	for name, tc := range map[string]struct {
		check *VerificationRecord
		want  error
	}{
		"decided with no attempt": {edit(second, func(c *VerificationRecord) {
			c.Decision = VerificationDecision{Status: api.VerificationDecisionVerified, ReceiptID: "r9"}
		}), ErrDecisionUnsupported},
		"decision of the replaced check": {edit(second, func(c *VerificationRecord) { c.Decision = passed.Decision }), ErrDecisionUnsupported},
		"attempt of the replaced check": {edit(second, func(c *VerificationRecord) {
			c.History, c.Decision = passed.History, passed.Decision
		}), ErrCheckConflict},
		"back to an earlier pass":  {edit(failed, func(c *VerificationRecord) { c.Decision = passed.Decision }), ErrDecisionUnsupported},
		"given up after it failed": {edit(failed, func(c *VerificationRecord) { c.Decision = skippedCheck }), ErrDecisionUnsupported},
		"other expectation":        {edit(failed, func(c *VerificationRecord) { c.Objective.Predicate.Expected = "1" }), ErrCheckConflict},
		"other item":               {edit(failed, func(c *VerificationRecord) { c.Objective.ItemID = "p2" }), ErrCheckConflict},
		"forgotten attempt":        {passed, ErrCheckConflict},
		"rewritten attempt": {edit(failed, func(c *VerificationRecord) {
			c.History[1].Observation.Observed = "0"
		}), ErrCheckConflict},
		"receipt used twice": {edit(failed, func(c *VerificationRecord) {
			c.History = append(c.History, c.History[0])
			c.Decision = c.History[0].Decision
		}), ErrCheckConflict},
		"number not given out": {newCheck("s", "p1", 3), ErrCheckConflict},
	} {
		t.Run(name, func(t *testing.T) {
			before := readChecks(t, store, "s")
			if err := writeCheckEvents(t, store, 3, tc.check); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			if after := readChecks(t, store, "s"); !reflect.DeepEqual(after, before) {
				t.Errorf("a refused write changed the checks to %+v", after)
			}
		})
	}
	before := readChecks(t, store, "s")
	testutil.FailErr(t, "write the same again", writeCheckEvents(t, store, 3, failed, second))
	if after := readChecks(t, store, "s"); !reflect.DeepEqual(after, before) {
		t.Errorf("writing the same again changed the checks to %+v", after)
	}
}

// A receipt belongs to one check of an item, whichever of its checks is written
// first. What a refused write tried is not there after the store is reopened.
func TestAReceiptBelongsToOneCheckOfAnItem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checks.db")
	store := testdbfixture.OpenPath(t, path)
	holders := map[string]int{"earlier": 0, "later": 1}
	for session, holder := range holders {
		testdbseed.InsertSession(t, store, session, testdbseed.DefaultProjectID)
		checks := []*VerificationRecord{newCheck(session, "p1", 1), newCheck(session, "p1", 2)}
		held := observed(checks[holder], "r1", "0", checks[holder].Objective.Artifact)
		testutil.FailErr(t, "record the receipt", writeCheckEvents(t, store, 3, append(checks, held)...))
		other := checks[1-holder]
		if err := writeCheckEvents(t, store, 3, observed(other, "r1", "0", other.Objective.Artifact)); !errors.Is(err, ErrCheckConflict) {
			t.Errorf("the %s check has the receipt, the other one got it too: %v", session, err)
		}
	}
	testutil.FailErr(t, "close store", store.Close())
	store = testdbfixture.OpenPath(t, path)
	for session, holder := range holders {
		for i, check := range readChecks(t, store, session) {
			if has := len(check.Record.History) == 1; has != (i == holder) || len(check.Record.History) > 1 {
				t.Errorf("%s: check %d holds %+v", session, i+1, check.Record.History)
			}
		}
	}
}

// Checks are read whatever epoch the ledger is in, and leave no text
// behind when their session is deleted.
func TestChecksLiveAsLongAsTheirSession(t *testing.T) {
	store := testdbfixture.Open(t, "checks.db")
	for _, session := range []string{"kept", "deleted"} {
		testdbseed.InsertSession(t, store, session, testdbseed.DefaultProjectID)
		check := newCheck(session, "p1", 1)
		testutil.FailErr(t, "record check", writeCheckEvents(t, store, 2, observed(check, "r1", "0", check.Objective.Artifact)))
	}
	before := readChecks(t, store, "kept")
	testutil.FailErr(t, "start an epoch and delete a session", inTx(t, store, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE event_log_state SET epoch = 'another'`); err != nil {
			return err
		}
		_, _, err := db.DeleteSessionTreeOnly(ctx, tx, "deleted")
		return err
	}))
	if after := readChecks(t, store, "kept"); len(after) != 1 || !reflect.DeepEqual(after, before) {
		t.Errorf("checks = %+v, want %+v", after, before)
	}
	var left int
	testutil.FailErr(t, "count events", store.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM event_log WHERE session_id IS NOT 'kept'`).Scan(&left))
	if left != 0 {
		t.Errorf("%d events outlive their session", left)
	}
}

func TestChecksAreDeclaredInTheOrderOfTheirNumbers(t *testing.T) {
	store := testdbfixture.Open(t, "checks.db")
	testdbseed.InsertSession(t, store, "s", testdbseed.DefaultProjectID)
	first := newCheck("s", "p1", 1)
	testutil.FailErr(t, "declare two checks and skip to check seven", writeCheckEvents(t, store, 8, first, newCheck("s", "p2", 7)))
	if err := writeCheckEvents(t, store, 8, newCheck("s", "p2", 4)); !errors.Is(err, ErrCheckConflict) {
		t.Fatalf("declaration after a later check: %v", err)
	}
	testutil.FailErr(t, "append to check one", writeCheckEvents(t, store, 8, observed(first, "late", "1", first.Objective.Artifact)))

	start := make(chan struct{})
	done := make(chan error, 2)
	for _, item := range []string{"p3", "p4"} {
		go func() {
			<-start
			done <- writeCheckEvents(t, store, 9, newCheck("s", item, 8))
		}()
	}
	close(start)
	a, b := <-done, <-done
	if !((a == nil && errors.Is(b, ErrCheckConflict)) || (b == nil && errors.Is(a, ErrCheckConflict))) {
		t.Fatalf("competing declarations: %v, %v", a, b)
	}
	held := readChecks(t, store, "s")
	if len(held) != 3 || held[0].Record.Decision.Status != api.VerificationDecisionFailed || held[1].Record.CheckID != 7 || held[2].Record.CheckID != 8 {
		t.Fatalf("checks after competing declarations: %+v", held)
	}
}
