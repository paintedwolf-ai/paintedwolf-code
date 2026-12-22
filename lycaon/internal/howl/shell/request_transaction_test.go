package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

type writableRecordsHost struct {
	*testHost
	readers *recordrelations.Readers
}

func (h writableRecordsHost) Open(ctx context.Context, op string, ro bool) (*Lease, error) {
	if op != recordsPath {
		return h.testHost.Open(ctx, op, ro)
	}
	h.holds++
	valid := func(ctx context.Context, id string) error {
		return h.Guard(ctx, []string{id}, func() error { return nil })
	}
	return &Lease{
		RootID:        "records",
		New:           true,
		Memory:        true,
		ReadOnly:      true,
		Records:       true,
		RecordReaders: h.readers,
		Authorize:     valid,
		Validate:      func(ctx context.Context) error { return valid(ctx, "records") },
		Close:         func() error { h.holds--; return nil },
	}, nil
}

type fakeRequestSettler struct {
	mu               sync.Mutex
	findings         []recordrelations.SharedFindingsRow
	reservations     map[string]Reservation
	decisions        map[string]SettlementOutcome
	approveErr       error
	validateFn       func(CommitReceipt, []StagedMutation) error
	applyErr         error
	applyErrOnce     bool
	approveCalls     int
	reserveCalls     int
	applyCalls       int
	releaseCalls     int
	recoveryFailures []string
	heldDuringAppr   bool
}

func newFakeRequestSettler() *fakeRequestSettler {
	return &fakeRequestSettler{
		reservations: map[string]Reservation{},
		decisions:    map[string]SettlementOutcome{},
	}
}

func receiptKey(r CommitReceipt) string {
	return fmt.Sprintf("%s|%s|%s|%d", r.SessionID, r.SessionIncarnation, r.OperationID, r.Ordinal)
}

func (f *fakeRequestSettler) LookupDecision(_ context.Context, receipt CommitReceipt) (SettlementOutcome, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out, ok := f.decisions[receiptKey(receipt)]
	return out, ok, nil
}

func (f *fakeRequestSettler) Approve(_ context.Context, _ CommitReceipt, _ []StagedMutation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.approveCalls++
	if len(f.reservations) > 0 {
		f.heldDuringAppr = true
	}
	return f.approveErr
}

func (f *fakeRequestSettler) ReserveAndValidate(_ context.Context, receipt CommitReceipt, mutations []StagedMutation) (Reservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reserveCalls++
	res := Reservation{Receipt: receipt, Mutations: mutations}
	k := receiptKey(receipt)
	f.reservations[k] = res
	if f.validateFn != nil {
		if err := f.validateFn(receipt, mutations); err != nil {
			delete(f.reservations, k)
			f.releaseCalls++
			return Reservation{}, err
		}
	}
	return res, nil
}

func (f *fakeRequestSettler) Apply(_ context.Context, res Reservation) (SettlementOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applyCalls++
	if f.applyErr != nil {
		err := f.applyErr
		if f.applyErrOnce {
			f.applyErr = nil
		}
		return SettlementOutcome{Receipt: res.Receipt, Status: "partial_recovery"}, err
	}
	var added []string
	for _, m := range res.Mutations {
		if m.Relation != "shared_findings" {
			continue
		}
		switch m.Op {
		case StagedInsert:
			id, _ := m.Values["finding_id"].(string)
			sum, _ := m.Values["summary"].(string)
			body, _ := m.Values["body"].(string)
			var refPtr *string
			if r, ok := m.Values["ref"].(string); ok {
				refPtr = &r
			}
			f.findings = append(f.findings, recordrelations.SharedFindingsRow{
				FindingId: id,
				Seq:       int64(len(f.findings) + 1),
				Summary:   sum,
				Body:      body,
				Ref:       refPtr,
				CreatedAt: "2026-12-22T00:00:00Z",
			})
			added = append(added, id)
		case StagedUpdate:
			id, _ := m.Values["finding_id"].(string)
			sum, _ := m.Values["summary"].(string)
			body, _ := m.Values["body"].(string)
			for i := range f.findings {
				if f.findings[i].FindingId == id {
					f.findings[i].Summary = sum
					f.findings[i].Body = body
				}
			}
		case StagedDelete:
			id, _ := m.Before["finding_id"].(string)
			for i := range f.findings {
				if f.findings[i].FindingId == id {
					f.findings = append(f.findings[:i], f.findings[i+1:]...)
					break
				}
			}
		}
	}
	k := receiptKey(res.Receipt)
	out := SettlementOutcome{
		Receipt: res.Receipt,
		Status:  "applied",
		Components: []ComponentOutcome{
			{Relation: "shared_findings", Status: "applied", Added: added},
		},
	}
	f.decisions[k] = out
	delete(f.reservations, k)
	return out, nil
}

func (f *fakeRequestSettler) ReleaseReservation(_ context.Context, receipt CommitReceipt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseCalls++
	delete(f.reservations, receiptKey(receipt))
	return nil
}

func (f *fakeRequestSettler) ListReservations(_ context.Context) ([]Reservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Reservation, 0, len(f.reservations))
	for _, r := range f.reservations {
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeRequestSettler) RecordRecoveryFailure(_ context.Context, res Reservation, _ SettlementOutcome, cause error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recoveryFailures = append(f.recoveryFailures, receiptKey(res.Receipt)+":"+cause.Error())
	return nil
}

func (f *fakeRequestSettler) readers() *recordrelations.Readers {
	return &recordrelations.Readers{
		SharedFindings: func(_ context.Context, _ recordrelations.Request) ([]recordrelations.SharedFindingsRow, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			out := make([]recordrelations.SharedFindingsRow, len(f.findings))
			copy(out, f.findings)
			return out, nil
		},
		Messages: func(_ context.Context, _ recordrelations.Request) ([]recordrelations.MessagesRow, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m-1", Ord: 1, Role: "user", CreatedAt: "2026-12-22T00:00:00Z", SourceSeq: 1, Body: "secret transcript"},
			}, nil
		},
	}
}

func sharedFindingsSpec() recordrelations.WriteSpec {
	return recordrelations.WriteSpec{
		Relation:      recordrelations.SharedFindings,
		Forms:         []recordrelations.WriteForm{recordrelations.WriteFormInsert, recordrelations.WriteFormInsertSelect},
		HostColumns:   []string{"finding_id", "seq", "worker_id", "agent", "created_at"},
		PermanentRows: true,
		IDColumn:      "finding_id",
		Defaults:      map[string]any{"seq": int64(0), "created_at": ""},
		Settles:       recordrelations.SettleCommit,
		Effect:        recordrelations.EffectHostState,
		Service:       "findings.Append",
	}
}

func newSequentialMinter(prefix string) func(context.Context, string, string) (any, error) {
	var mu sync.Mutex
	var n int64
	return func(_ context.Context, _, _ string) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		n++
		return fmt.Sprintf("%s-%d", prefix, n), nil
	}
}

func TestRecordsTransactionStagingReadBackSavepointRollbackAndCommit(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	// OpenSession (Python route): stage, read back minted ID, savepoint rollback, commit.
	conn, err := OpenSession(t.Context(), Invocation{
		Args:               []string{recordsPath},
		Broker:             broker,
		Budget:             h,
		OperationID:        "tx-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
	}, true)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = conn.Close() }()

	execNoRows := func(sql string) {
		t.Helper()
		cur, err := conn.Execute(sql, Parameters{})
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		if err := cur.Close(); err != nil {
			t.Fatalf("close %s: %v", sql, err)
		}
	}
	queryAll := func(sql string) [][]any {
		t.Helper()
		cur, err := conn.Execute(sql, Parameters{})
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		defer func() { _ = cur.Close() }()
		var out [][]any
		for {
			row, err := cur.Next()
			if err != nil {
				t.Fatalf("next %s: %v", sql, err)
			}
			if row == nil {
				break
			}
			out = append(out, row)
		}
		return out
	}

	execNoRows("BEGIN")
	execNoRows("INSERT INTO shared_findings(summary, body, ref) VALUES ('s1', 'b1', 'r1')")
	if settler.applyCalls != 0 {
		t.Fatalf("apply ran before COMMIT: %d", settler.applyCalls)
	}
	// Read back own staged row including host-minted ID.
	rows := queryAll("SELECT finding_id, summary FROM shared_findings ORDER BY finding_id")
	if len(rows) != 1 || rows[0][0] != "f-1" || rows[0][1] != "s1" {
		t.Fatalf("staged read-back got %v, want [[f-1 s1]]", rows)
	}

	// Savepoint + rollback discards sp1 row, never reuses f-2.
	execNoRows("SAVEPOINT sp1")
	execNoRows("INSERT INTO shared_findings(summary, body, ref) VALUES ('s2', 'b2', 'r2')")
	execNoRows("ROLLBACK TO sp1")
	execNoRows("RELEASE sp1")

	rows = queryAll("SELECT finding_id, summary FROM shared_findings ORDER BY finding_id")
	if len(rows) != 1 || rows[0][0] != "f-1" {
		t.Fatalf("after ROLLBACK TO sp1 got %v, want only f-1", rows)
	}

	// Insert after savepoint rollback gets monotonic f-3 (f-2 never reused).
	execNoRows("INSERT INTO shared_findings(summary, body, ref) VALUES ('s3', 'b3', 'r3')")
	execNoRows("COMMIT")

	if settler.applyCalls != 1 || settler.approveCalls != 1 || settler.reserveCalls != 1 {
		t.Fatalf("unexpected settlement counts: approve=%d reserve=%d apply=%d", settler.approveCalls, settler.reserveCalls, settler.applyCalls)
	}
	if settler.heldDuringAppr {
		t.Fatal("reservation was held during Approve")
	}
	if len(settler.findings) != 2 || settler.findings[0].FindingId != "f-1" || settler.findings[1].FindingId != "f-3" {
		t.Fatalf("settled findings = %+v, want [f-1, f-3]", settler.findings)
	}

	// Explicit ROLLBACK discards staged rows and applies nothing.
	execNoRows("BEGIN")
	execNoRows("INSERT INTO shared_findings(summary, body, ref) VALUES ('discarded', 'b', 'r')")
	execNoRows("ROLLBACK")
	if settler.applyCalls != 1 || len(settler.findings) != 2 {
		t.Fatalf("ROLLBACK leaked staged row: applyCalls=%d findings=%+v", settler.applyCalls, settler.findings)
	}
}

func TestRecordsTransactionShellRunAutocommitAndAttachedRecords(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	// Direct records.db autocommit INSERT + SELECT in one Run.
	var out, stderr bytes.Buffer
	res, err := Run(t.Context(), Invocation{
		Args:               []string{"-readonly", recordsPath, "INSERT INTO shared_findings(summary, body, ref) VALUES ('auto1', 'b1', 'r1'); SELECT finding_id, summary FROM shared_findings"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "run-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("Run direct records autocommit: res=%+v err=%v stderr=%q", res, err, stderr.String())
	}
	if strings.TrimSpace(out.String()) != "f-1|auto1" {
		t.Fatalf("stdout=%q, want f-1|auto1", out.String())
	}
	if len(res.RequestCommits) != 1 || res.RequestCommits[0].Status != "applied" {
		t.Fatalf("RequestCommits=%+v, want 1 applied", res.RequestCommits)
	}

	// Attached records.db on a read-only root: records write succeeds, root write fails read-only.
	out.Reset()
	stderr.Reset()
	res, err = Run(t.Context(), Invocation{
		Args:               []string{"-readonly", mainPath, "ATTACH '" + recordsPath + "' AS records; INSERT INTO records.shared_findings(summary, body, ref) VALUES ('attached1', 'b2', 'r2')"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "run-op-2",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("Run attached records write: res=%+v err=%v stderr=%q", res, err, stderr.String())
	}
	if len(settler.findings) != 2 || settler.findings[1].Summary != "attached1" {
		t.Fatalf("findings=%+v, want attached1", settler.findings)
	}

	// Same read-only root refuses writing a root table.
	_, err = Run(t.Context(), Invocation{
		Args:               []string{"-readonly", mainPath, "CREATE TABLE main.should_fail(x INT)"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "run-op-3",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if Kind(err) != ReadOnly {
		t.Fatalf("root write in read-only session: kind=%q err=%v, want ReadOnly", Kind(err), err)
	}

	// Ask mode / empty WritableRecords refuses writes with RecordsReadOnly.
	_, err = Run(t.Context(), Invocation{
		Args:        []string{"-readonly", recordsPath, "INSERT INTO shared_findings(summary, body, ref) VALUES ('no', 'no', 'no')"},
		Broker:      broker,
		Budget:      h,
		OperationID: "run-op-ask",
		Stdout:      &out,
		Stderr:      &stderr,
	})
	if Kind(err) != RecordsReadOnly {
		t.Fatalf("Ask mode write: kind=%q err=%v, want RecordsReadOnly", Kind(err), err)
	}
}

func TestRecordsTransactionSharedRefusals(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	runSQL := func(spec recordrelations.WriteSpec, sql string) error {
		var out, stderr bytes.Buffer
		_, err := Run(t.Context(), Invocation{
			Args:                 []string{"-readonly", recordsPath, sql},
			Broker:               broker,
			Budget:               h,
			OperationID:          "refusal-op",
			SessionID:            "sess-1",
			SessionIncarnation:   "inc-1",
			WritableRecords:      map[string]recordrelations.WriteSpec{"shared_findings": spec},
			ReservedRequestNames: []string{"plan", "plan_checks", "result_acknowledgements", "shared_findings"},
			IDMinter:             minter,
			RequestSettler:       settler,
			Stdout:               &out,
			Stderr:               &stderr,
		})
		return err
	}

	base := sharedFindingsSpec()

	// 1. COMMAND_DATABASE_HOST_OWNED: explicit host column, positional insert, rowid aliases, update host col.
	for _, tc := range []struct {
		name    string
		spec    recordrelations.WriteSpec
		sql     string
		wantCol string
	}{
		{"insert_host_col", base, "INSERT INTO shared_findings(finding_id, summary, body) VALUES (NULL, 's', 'b')", "finding_id"},
		{"insert_host_seq", base, "INSERT INTO shared_findings(seq, summary, body) VALUES (1, 's', 'b')", "seq"},
		{"insert_positional", base, "INSERT INTO shared_findings VALUES ('x', 1, NULL, NULL, 's', 'b', NULL, 'now')", "finding_id"},
		{"insert_rowid", base, "INSERT INTO shared_findings(rowid, summary, body) VALUES (1, 's', 'b')", "rowid"},
		{"insert_oid", base, "INSERT INTO shared_findings(oid, summary, body) VALUES (1, 's', 'b')", "oid"},
		{"insert__rowid_", base, "INSERT INTO shared_findings(_rowid_, summary, body) VALUES (1, 's', 'b')", "_rowid_"},
		{"update_host_col", recordrelations.WriteSpec{
			Relation:    recordrelations.SharedFindings,
			Forms:       []recordrelations.WriteForm{recordrelations.WriteFormInsert, recordrelations.WriteFormUpdate},
			HostColumns: []string{"finding_id", "seq"},
		}, "UPDATE shared_findings SET seq = 9", "seq"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runSQL(tc.spec, tc.sql)
			if Kind(err) != DatabaseHostOwned {
				t.Fatalf("got kind=%q err=%v, want DatabaseHostOwned", Kind(err), err)
			}
			ho, ok := DatabaseHostOwnedRefusal(err)
			if !ok || ho.Table != "shared_findings" || ho.Column != tc.wantCol {
				t.Fatalf("HostOwnedRefusal=%+v ok=%v, want table=shared_findings col=%s", ho, ok, tc.wantCol)
			}
		})
	}

	// 2. COMMAND_PLAN_INVALID structured reasons.
	immutableSpec := sharedFindingsSpec()
	immutableSpec.ImmutableRows = true

	for _, tc := range []struct {
		name        string
		spec        recordrelations.WriteSpec
		sql         string
		wantReason  string
		wantTrigger string
	}{
		{"delete_permanent", base, "DELETE FROM shared_findings", admit.ReasonRowsArePermanent, ""},
		{"update_insert_only_permanent", base, "UPDATE shared_findings SET summary = 'x'", admit.ReasonRowsArePermanent, ""},
		{"update_check_immutable", immutableSpec, "UPDATE shared_findings SET summary = 'x'", admit.ReasonCheckImmutable, ""},
		{"insert_or_replace", base, "INSERT OR REPLACE INTO shared_findings(summary, body) VALUES ('s', 'b')", admit.ReasonConflictClause, ""},
		{"insert_or_ignore", base, "INSERT OR IGNORE INTO shared_findings(summary, body) VALUES ('s', 'b')", admit.ReasonConflictClause, ""},
		{"replace_into", base, "REPLACE INTO shared_findings(summary, body) VALUES ('s', 'b')", admit.ReasonConflictClause, ""},
		{"upsert_on_conflict", base, "INSERT INTO shared_findings(summary, body) VALUES ('s', 'b') ON CONFLICT DO NOTHING", admit.ReasonConflictClause, ""},
		{"ddl_create_table_records", base, "CREATE TABLE main.extra(x INT)", admit.ReasonSchemaProtected, ""},
		{"ddl_drop_record_table", base, "DROP TABLE shared_findings", admit.ReasonSchemaProtected, ""},
		{"ddl_alter_record_table", base, "ALTER TABLE shared_findings ADD COLUMN z TEXT", admit.ReasonSchemaProtected, ""},
		{"name_reserved_temp_table", base, "CREATE TEMP TABLE plan(id INT)", admit.ReasonNameReserved, ""},
		{"name_reserved_temp_view", base, "CREATE TEMP VIEW plan_checks AS SELECT 1", admit.ReasonNameReserved, ""},
		{"name_reserved_temp_trigger", base, "CREATE TEMP TABLE t(x INT); CREATE TEMP TRIGGER result_acknowledgements AFTER INSERT ON t BEGIN SELECT 1; END", admit.ReasonNameReserved, ""},
		{"trigger_writes_request_table", base, "CREATE TEMP TABLE t(x TEXT); CREATE TEMP TRIGGER sneak AFTER INSERT ON t BEGIN INSERT INTO shared_findings(summary, body) VALUES (NEW.x, 'b'); END; INSERT INTO t VALUES ('hi')", admit.ReasonSchemaProtected, "sneak"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runSQL(tc.spec, tc.sql)
			if Kind(err) != PlanInvalid {
				t.Fatalf("got kind=%q err=%v, want PlanInvalid", Kind(err), err)
			}
			inv, ok := PlanInvalidRefusal(err)
			if !ok || inv.Reason != tc.wantReason {
				t.Fatalf("PlanInvalidRefusal=%+v ok=%v, want reason=%s", inv, ok, tc.wantReason)
			}
			if tc.wantTrigger != "" && inv.Trigger != tc.wantTrigger {
				t.Fatalf("Trigger=%q, want %q", inv.Trigger, tc.wantTrigger)
			}
		})
	}

	// Positive control: a TEMP trigger writing another TEMP table succeeds.
	if err := runSQL(base, "CREATE TEMP TABLE t1(x TEXT); CREATE TEMP TABLE t2(x TEXT); CREATE TEMP TRIGGER ok_trig AFTER INSERT ON t1 BEGIN INSERT INTO t2 VALUES (NEW.x); END; INSERT INTO t1 VALUES ('ok')"); err != nil {
		t.Fatalf("TEMP trigger to TEMP table failed: %v", err)
	}
}

func TestRecordsTransactionCopyRefusalDiscardsOpenTxPreservesPriorCommit(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	conn, err := OpenSession(t.Context(), Invocation{
		Args:               []string{recordsPath},
		Broker:             broker,
		Budget:             h,
		OperationID:        "copy-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
	}, true)
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	defer func() { _ = conn.Close() }()

	exec := func(sql string) error {
		cur, err := conn.Execute(sql, Parameters{})
		if err != nil {
			return err
		}
		return cur.Close()
	}

	// Commit 1 before any protected read stands.
	if err := exec("INSERT INTO shared_findings(summary, body, ref) VALUES ('before', 'b1', 'r1')"); err != nil {
		t.Fatalf("early commit: %v", err)
	}
	if len(settler.findings) != 1 {
		t.Fatalf("findings=%d, want 1", len(settler.findings))
	}

	// Open tx stages a row, then reads non-persistable `messages`, then attempts a protected write.
	if err := exec("BEGIN"); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	if err := exec("INSERT INTO shared_findings(summary, body, ref) VALUES ('uncommitted', 'b2', 'r2')"); err != nil {
		t.Fatalf("stage uncommitted: %v", err)
	}
	if err := exec("SELECT body FROM messages"); err != nil {
		t.Fatalf("read messages: %v", err)
	}
	err = exec("INSERT INTO shared_findings(summary, body, ref) VALUES ('leaked', 'b3', 'r3')")
	if Kind(err) != RecordsCopyRefused {
		t.Fatalf("protected write after messages read: kind=%q err=%v, want RecordsCopyRefused", Kind(err), err)
	}
	// Open transaction's staged row must be discarded; commit 1 stands.
	if len(settler.findings) != 1 || settler.findings[0].Summary != "before" {
		t.Fatalf("findings after copy refusal = %+v, want only 'before'", settler.findings)
	}
}

func TestRecordsTransactionWholeCommitRefusalIdempotencyAndStartupRecovery(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	// 1. Whole-commit refusal from ReserveAndValidate leaves nothing applied and releases reservation.
	settler.validateFn = func(_ CommitReceipt, muts []StagedMutation) error {
		for _, m := range muts {
			if m.Values["summary"] == "bad" {
				return &admit.RequestInvalidError{Table: "shared_findings", Reason: "label_invalid", RowID: fmt.Sprint(m.MintedID)}
			}
		}
		return nil
	}
	var out, stderr bytes.Buffer
	_, err := Run(t.Context(), Invocation{
		Args:               []string{"-readonly", recordsPath, "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('good', 'b1'); INSERT INTO shared_findings(summary, body) VALUES ('bad', 'b2'); COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "refuse-whole-op",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if Kind(err) != PlanInvalid {
		t.Fatalf("whole-commit validation failure: kind=%q err=%v, want PlanInvalid", Kind(err), err)
	}
	if inv, ok := PlanInvalidRefusal(err); !ok || inv.Reason != "label_invalid" || inv.RowID == "" {
		t.Fatalf("PlanInvalidRefusal=%+v ok=%v, want reason=label_invalid with RowID", inv, ok)
	}
	if len(settler.findings) != 0 || len(settler.reservations) != 0 {
		t.Fatalf("whole-commit refusal leaked state: findings=%d reservations=%d", len(settler.findings), len(settler.reservations))
	}

	// 2. Durable decision idempotency: retrying same OperationID + SessionIncarnation applies nothing twice.
	settler.validateFn = nil
	runSameOp := func() Result {
		t.Helper()
		res, err := Run(t.Context(), Invocation{
			Args:               []string{"-readonly", recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('once', 'b')"},
			Broker:             broker,
			Budget:             h,
			OperationID:        "idem-op-1",
			SessionID:          "sess-1",
			SessionIncarnation: "inc-1",
			WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
			IDMinter:           minter,
			RequestSettler:     settler,
			Stdout:             &out,
			Stderr:             &stderr,
		})
		if err != nil {
			t.Fatalf("runSameOp: %v", err)
		}
		return res
	}
	runSameOp()
	runSameOp()
	if settler.applyCalls != 1 || len(settler.findings) != 1 {
		t.Fatalf("retry duplicated apply: applyCalls=%d findings=%d", settler.applyCalls, len(settler.findings))
	}

	// 3. SettleInvocationEnd validates at COMMIT but applies only when invocation ends.
	endSpec := sharedFindingsSpec()
	endSpec.Settles = recordrelations.SettleInvocationEnd
	conn, err := OpenSession(t.Context(), Invocation{
		Args:               []string{recordsPath},
		Broker:             broker,
		Budget:             h,
		OperationID:        "end-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": endSpec},
		IDMinter:           minter,
		RequestSettler:     settler,
	}, true)
	if err != nil {
		t.Fatalf("OpenSession endSpec: %v", err)
	}
	cur, err := conn.Execute("INSERT INTO shared_findings(summary, body) VALUES ('at-end', 'b')", Parameters{})
	if err != nil {
		t.Fatalf("insert invocation_end: %v", err)
	}
	_ = cur.Close()
	if settler.applyCalls != 1 {
		t.Fatalf("invocation_end applied early at commit: applyCalls=%d", settler.applyCalls)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("conn.Close: %v", err)
	}
	if settler.applyCalls != 2 || len(settler.findings) != 2 {
		t.Fatalf("invocation_end did not apply on Close: applyCalls=%d findings=%d", settler.applyCalls, len(settler.findings))
	}

	// 4. Startup recovery: replays held reservation once, skips already-decided receipt,
	// and never blocks startup when Apply fails on one reservation.
	r1 := CommitReceipt{SessionID: "sess-1", SessionIncarnation: "inc-1", OperationID: "idem-op-1", Ordinal: 1} // already decided!
	r2 := CommitReceipt{SessionID: "sess-1", SessionIncarnation: "inc-1", OperationID: "crash-op-2", Ordinal: 1}
	r3 := CommitReceipt{SessionID: "sess-1", SessionIncarnation: "inc-1", OperationID: "crash-op-3", Ordinal: 1}
	settler.reservations[receiptKey(r1)] = Reservation{Receipt: r1, Mutations: []StagedMutation{{Relation: "shared_findings", Op: StagedInsert, Values: map[string]any{"finding_id": "dup", "summary": "dup", "body": "b"}}}}
	settler.reservations[receiptKey(r2)] = Reservation{Receipt: r2, Mutations: []StagedMutation{{Relation: "shared_findings", Op: StagedInsert, Values: map[string]any{"finding_id": "rec-2", "summary": "rec-2", "body": "b"}}}}
	settler.reservations[receiptKey(r3)] = Reservation{Receipt: r3, Mutations: []StagedMutation{{Relation: "shared_findings", Op: StagedInsert, Values: map[string]any{"finding_id": "rec-3", "summary": "rec-3", "body": "b"}}}}
	settler.applyErr = errors.New("injected step-4 failure")
	settler.applyErrOnce = true

	reports, err := RecoverReservations(t.Context(), settler, settler)
	if err != nil {
		t.Fatalf("RecoverReservations: %v", err)
	}
	if len(reports) != 3 {
		t.Fatalf("reports=%d, want 3", len(reports))
	}
	var skipped, failed, applied int
	for _, rep := range reports {
		switch {
		case rep.Skipped:
			skipped++
		case rep.Err != nil:
			failed++
		default:
			applied++
		}
	}
	if skipped != 1 || failed != 1 || applied != 1 {
		t.Fatalf("recovery counts skipped=%d failed=%d applied=%d, want 1/1/1", skipped, failed, applied)
	}
	if len(settler.reservations) != 0 {
		t.Fatalf("reservations remaining after recovery: %d, want 0", len(settler.reservations))
	}
	if len(settler.recoveryFailures) != 1 {
		t.Fatalf("recoveryFailures=%v, want 1 recorded failure", settler.recoveryFailures)
	}
}

func TestRecordsTransactionUpdateDeleteStagedOnlyAndApprovalDecline(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	rwSpec := recordrelations.WriteSpec{
		Relation:    recordrelations.SharedFindings,
		Forms:       []recordrelations.WriteForm{recordrelations.WriteFormInsert, recordrelations.WriteFormInsertSelect, recordrelations.WriteFormUpdate, recordrelations.WriteFormDelete},
		HostColumns: []string{"finding_id", "seq", "worker_id", "agent", "created_at"},
		IDColumn:    "finding_id",
		Defaults:    map[string]any{"seq": int64(0), "created_at": ""},
		Settles:     recordrelations.SettleCommit,
		Effect:      recordrelations.EffectHostState,
	}

	// 1. Seed one row, then UPDATE and DELETE inside a transaction with read-back.
	var out, stderr bytes.Buffer
	_, err := Run(t.Context(), Invocation{
		Args:               []string{"-readonly", recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('v1', 'b1')"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "rw-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": rwSpec},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil {
		t.Fatalf("seed insert: %v", err)
	}

	out.Reset()
	_, err = Run(t.Context(), Invocation{
		Args:               []string{"-readonly", recordsPath, "BEGIN; UPDATE shared_findings SET summary = 'v2' WHERE finding_id = 'f-1'; SELECT summary FROM shared_findings WHERE finding_id = 'f-1'; COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "rw-op-2",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": rwSpec},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil {
		t.Fatalf("update tx: %v stderr=%q", err, stderr.String())
	}
	if strings.TrimSpace(out.String()) != "v2" {
		t.Fatalf("staged update read-back=%q, want v2", out.String())
	}
	if len(settler.findings) != 1 || settler.findings[0].Summary != "v2" {
		t.Fatalf("settled update findings=%+v, want v2", settler.findings)
	}

	// 2. Delete base row.
	_, err = Run(t.Context(), Invocation{
		Args:               []string{"-readonly", recordsPath, "DELETE FROM shared_findings WHERE finding_id = 'f-1'"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "rw-op-3",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": rwSpec},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil {
		t.Fatalf("delete tx: %v", err)
	}
	if len(settler.findings) != 0 {
		t.Fatalf("findings after delete=%+v, want empty", settler.findings)
	}

	// 3. Approval decline refuses whole commit with ReviewDenied and holds no reservation.
	settler.approveErr = errors.New("user declined")
	_, err = Run(t.Context(), Invocation{
		Args:               []string{"-readonly", recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('declined', 'b')"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "rw-op-4",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": rwSpec},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if Kind(err) != ReviewDenied {
		t.Fatalf("approval decline: kind=%q err=%v, want ReviewDenied", Kind(err), err)
	}
	if len(settler.findings) != 0 || len(settler.reservations) != 0 {
		t.Fatalf("approval decline leaked state: findings=%d reservations=%d", len(settler.findings), len(settler.reservations))
	}
	settler.approveErr = nil

	// 4. Fail closed when RequestSettler is nil.
	_, err = Run(t.Context(), Invocation{
		Args:            []string{"-readonly", recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('no-owner', 'b')"},
		Broker:          broker,
		Budget:          h,
		OperationID:     "rw-op-5",
		WritableRecords: map[string]recordrelations.WriteSpec{"shared_findings": rwSpec},
		IDMinter:        minter,
		Stdout:          &out,
		Stderr:          &stderr,
	})
	if Kind(err) != Admission {
		t.Fatalf("missing settler: kind=%q err=%v, want Admission", Kind(err), err)
	}

	// 5. ReadBackStagedOnly hides backing rows and shows only current tx staged rows.
	settler.findings = append(settler.findings, recordrelations.SharedFindingsRow{FindingId: "existing", Seq: 1, Summary: "old", Body: "old", CreatedAt: "now"})
	stagedOnly := sharedFindingsSpec()
	stagedOnly.ReadBackStagedOnly = true
	out.Reset()
	_, err = Run(t.Context(), Invocation{
		Args:               []string{"-readonly", recordsPath, "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('new-only', 'b'); SELECT summary FROM shared_findings; ROLLBACK"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "rw-op-6",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": stagedOnly},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if err != nil {
		t.Fatalf("staged-only read-back: %v", err)
	}
	if strings.TrimSpace(out.String()) != "new-only" {
		t.Fatalf("staged-only stdout=%q, want new-only", out.String())
	}
}
