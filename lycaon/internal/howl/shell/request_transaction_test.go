package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

type writableRecordsHost struct {
	*testHost
	readers                *recordrelations.Readers
	failPublish            error
	failPublishAfterCommit error
	forceReadOnlyMain      bool
}

func (h *writableRecordsHost) Open(ctx context.Context, op string, ro bool) (*Lease, error) {
	if op != recordsPath {
		l, err := h.testHost.Open(ctx, op, ro || h.forceReadOnlyMain)
		if err != nil || l == nil {
			return l, err
		}
		if h.forceReadOnlyMain {
			l.ReadOnly = true
		}
		origPub := l.Publish
		l.Publish = func(ctx context.Context, gen int64, commit func() error) error {
			if h.failPublish != nil {
				return h.failPublish
			}
			var err error
			if origPub != nil {
				err = origPub(ctx, gen, commit)
			} else {
				err = commit()
			}
			if err != nil {
				return err
			}
			if h.failPublishAfterCommit != nil {
				pubErr := h.failPublishAfterCommit
				h.failPublishAfterCommit = nil
				return pubErr
			}
			return nil
		}
		return l, nil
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
	mu                        sync.Mutex
	findings                  []recordrelations.SharedFindingsRow
	scanRuns                  []recordrelations.ScanRunsRow
	deferredApplied           []string
	applied                   []StagedMutation
	reservations              map[string]Reservation
	liveReservations          map[string]bool
	witnesses                 map[string]bool
	decisions                 map[string]SettlementOutcome
	approveErr                error
	validateFn                func(CommitReceipt, []StagedMutation) error
	commitResErr              error
	commitResErrOnce          bool
	commitResPersistBeforeErr bool
	commitResOverrideReceipt  *CommitReceipt
	commitResOverrideOnce     bool
	reserveMutateFn           func(Reservation) Reservation
	commitMutateFn            func(Reservation) Reservation
	claimMutateFn             func(Reservation) Reservation
	lookupErr                 error
	lookupErrOnce             bool
	lookupErrSkip             int
	releaseErr                error
	releaseErrOnce            bool
	applyCommitErr            error
	applyCommitErrOnce        bool
	applyDeferredErr          error
	recordFailErr             error
	recordFailErrOnce         bool
	approveCalls              int
	reserveCalls              int
	commitResCalls            int
	restoreWitnessCalls       int
	applyCommitCalls          int
	applyDeferredCalls        int
	releaseCalls              int
	recoveryFailures          []string
	events                    []string
	heldDuringAppr            bool
}

func newFakeRequestSettler() *fakeRequestSettler {
	return &fakeRequestSettler{
		reservations:     map[string]Reservation{},
		liveReservations: map[string]bool{},
		witnesses:        map[string]bool{},
		decisions:        map[string]SettlementOutcome{},
	}
}

func receiptKey(r CommitReceipt) string {
	return fmt.Sprintf("%s|%s|%d", r.SessionID, r.OperationID, r.Ordinal)
}

func (f *fakeRequestSettler) LookupDecision(_ context.Context, receipt CommitReceipt) (SettlementOutcome, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookupErr != nil {
		if f.lookupErrSkip > 0 {
			f.lookupErrSkip--
		} else {
			err := f.lookupErr
			if f.lookupErrOnce {
				f.lookupErr = nil
			}
			return SettlementOutcome{}, false, err
		}
	}
	out, ok := f.decisions[receiptKey(receipt)]
	return out, ok, nil
}

func (f *fakeRequestSettler) Approve(_ context.Context, _ CommitReceipt, _ []StagedMutation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.approveCalls++
	for _, r := range f.reservations {
		if r.Phase == ReservationPrepared {
			f.heldDuringAppr = true
		}
	}
	return f.approveErr
}

func (f *fakeRequestSettler) ReserveAndValidate(_ context.Context, receipt CommitReceipt, mutations []StagedMutation) (Reservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reserveCalls++
	var commitMuts, endMuts []StagedMutation
	for _, m := range mutations {
		if m.Settles == recordrelations.SettleInvocationEnd {
			endMuts = append(endMuts, m)
		} else {
			commitMuts = append(commitMuts, m)
		}
	}
	res := Reservation{
		Receipt:      receipt,
		Phase:        ReservationPrepared,
		Mutations:    commitMuts,
		Deferred:     endMuts,
		CommitDone:   len(commitMuts) == 0,
		DeferredDone: len(endMuts) == 0,
	}
	k := receiptKey(receipt)
	f.reservations[k] = res
	if f.validateFn != nil {
		if err := f.validateFn(receipt, mutations); err != nil {
			delete(f.reservations, k)
			f.releaseCalls++
			return Reservation{}, err
		}
	}
	if f.reserveMutateFn != nil {
		fn := f.reserveMutateFn
		f.reserveMutateFn = nil
		return fn(cloneReservation(res)), nil
	}
	return res, nil
}

func (f *fakeRequestSettler) CommitReservation(_ context.Context, receipt CommitReceipt) (Reservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commitResCalls++
	f.events = append(f.events, "commit_reservation:"+receiptKey(receipt))
	k := receiptKey(receipt)
	if f.commitResErr != nil && !f.commitResPersistBeforeErr {
		err := f.commitResErr
		if f.commitResErrOnce {
			f.commitResErr = nil
		}
		return Reservation{}, err
	}
	res, ok := f.reservations[k]
	if !ok {
		return Reservation{}, fmt.Errorf("%w: missing prepared reservation", ErrReservationNotFound)
	}
	res.Phase = ReservationCommitted
	f.reservations[k] = res
	// Record initial durable decision progress so deferred-only commits also have durable identity.
	f.decisions[k] = SettlementOutcome{
		Receipt:      receipt,
		Status:       "committed",
		CommitDone:   res.CommitDone,
		DeferredDone: res.DeferredDone,
	}
	if f.commitResErr != nil && f.commitResPersistBeforeErr {
		err := f.commitResErr
		if f.commitResErrOnce {
			f.commitResErr = nil
		}
		f.commitResPersistBeforeErr = false
		return Reservation{}, err
	}
	if f.commitResOverrideReceipt != nil {
		ov := *f.commitResOverrideReceipt
		if f.commitResOverrideOnce {
			f.commitResOverrideReceipt = nil
		}
		res.Receipt = ov
		return res, nil
	}
	if f.commitMutateFn != nil {
		fn := f.commitMutateFn
		f.commitMutateFn = nil
		return fn(cloneReservation(res)), nil
	}
	return res, nil
}

func (f *fakeRequestSettler) RestoreCommittedWitness(_ context.Context, res Reservation) (Reservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restoreWitnessCalls++
	k := receiptKey(res.Receipt)
	res.Phase = ReservationCommitted
	f.reservations[k] = cloneReservation(res)
	f.decisions[k] = SettlementOutcome{
		Receipt:      res.Receipt,
		Status:       "committed",
		CommitDone:   res.CommitDone,
		DeferredDone: res.DeferredDone,
	}
	return cloneReservation(res), nil
}

func (f *fakeRequestSettler) applyMutationsLocked(muts []StagedMutation) []string {
	var added []string
	f.applied = append(f.applied, cloneStagedMutations(muts)...)
	for _, m := range muts {
		switch m.Relation {
		case "shared_findings":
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
		case "host_resources":
			id, _ := m.Values["id"].(string)
			name, _ := m.Values["name"].(string)
			f.deferredApplied = append(f.deferredApplied, id+":"+name)
			added = append(added, id)
		case "scan_runs":
			switch m.Op {
			case StagedInsert:
			case StagedUpdate:
				id, _ := m.Values["scan_id"].(string)
				state, _ := m.Values["state"].(string)
				for i := range f.scanRuns {
					if f.scanRuns[i].ScanId == id {
						f.scanRuns[i].State = state
					}
				}
			case StagedDelete:
				id, _ := m.Before["scan_id"].(string)
				for i := range f.scanRuns {
					if f.scanRuns[i].ScanId == id {
						f.scanRuns = append(f.scanRuns[:i], f.scanRuns[i+1:]...)
						break
					}
				}
			}
		}
	}
	return added
}

func (f *fakeRequestSettler) ApplyCommit(_ context.Context, res Reservation) (SettlementOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applyCommitCalls++
	f.events = append(f.events, "apply_commit:"+receiptKey(res.Receipt))
	if f.applyCommitErr != nil {
		err := f.applyCommitErr
		if f.applyCommitErrOnce {
			f.applyCommitErr = nil
		}
		return SettlementOutcome{Receipt: res.Receipt, Status: "partial_recovery"}, err
	}
	added := f.applyMutationsLocked(res.Mutations)
	k := receiptKey(res.Receipt)
	cur := f.reservations[k]
	cur.CommitDone = true
	f.reservations[k] = cur
	out := f.decisions[k]
	out.Receipt = res.Receipt
	out.Status = "applied"
	out.CommitDone = true
	out.DeferredDone = cur.DeferredDone
	out.Components = append(out.Components, ComponentOutcome{Relation: "commit", Status: "applied", Added: added})
	f.decisions[k] = out
	if cur.CommitDone && cur.DeferredDone {
		delete(f.reservations, k)
	}
	return out, nil
}

func (f *fakeRequestSettler) ApplyDeferred(_ context.Context, res Reservation) (SettlementOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applyDeferredCalls++
	if f.applyDeferredErr != nil {
		return SettlementOutcome{Receipt: res.Receipt, Status: "partial_recovery"}, f.applyDeferredErr
	}
	added := f.applyMutationsLocked(res.Deferred)
	k := receiptKey(res.Receipt)
	cur := f.reservations[k]
	cur.DeferredDone = true
	f.reservations[k] = cur
	out := f.decisions[k]
	out.Receipt = res.Receipt
	out.Status = "applied"
	out.CommitDone = cur.CommitDone
	out.DeferredDone = true
	out.Components = append(out.Components, ComponentOutcome{Relation: "deferred", Status: "applied", Added: added})
	f.decisions[k] = out
	if cur.CommitDone && cur.DeferredDone {
		delete(f.reservations, k)
	}
	return out, nil
}

func (f *fakeRequestSettler) ReleaseReservation(_ context.Context, receipt CommitReceipt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseCalls++
	if f.releaseErr != nil {
		err := f.releaseErr
		if f.releaseErrOnce {
			f.releaseErr = nil
		}
		return err
	}
	delete(f.reservations, receiptKey(receipt))
	return nil
}

func (f *fakeRequestSettler) ListAbandonedReservations(_ context.Context, scope RecoveryScope) ([]Reservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Reservation, 0, len(f.reservations))
	for k, r := range f.reservations {
		if f.liveReservations[k] {
			continue
		}
		if scope.SessionID != "" && r.Receipt.SessionID != scope.SessionID {
			continue
		}
		out = append(out, cloneReservation(r))
	}
	return out, nil
}

func (f *fakeRequestSettler) ClaimReservation(_ context.Context, receipt CommitReceipt, scope RecoveryScope) (Reservation, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := receiptKey(receipt)
	if f.liveReservations[k] {
		return Reservation{}, false, nil
	}
	res, ok := f.reservations[k]
	if !ok {
		return Reservation{}, false, nil
	}
	res.ClaimOwner = scope.OwnerID
	res.ClaimFence = scope.Fence
	f.reservations[k] = res
	if f.claimMutateFn != nil {
		return f.claimMutateFn(cloneReservation(res)), true, nil
	}
	return cloneReservation(res), true, nil
}

func (f *fakeRequestSettler) HasCommitWitness(_ context.Context, receipt CommitReceipt) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.witnesses[receiptKey(receipt)], nil
}

func (f *fakeRequestSettler) RecordFailureAndRelease(ctx context.Context, res Reservation, outcome SettlementOutcome, cause error) error {
	return f.RecordRecoveryFailureAndRelease(ctx, res, outcome, cause)
}

func (f *fakeRequestSettler) RecordRecoveryFailureAndRelease(_ context.Context, res Reservation, outcome SettlementOutcome, cause error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordFailErr != nil {
		err := f.recordFailErr
		if f.recordFailErrOnce {
			f.recordFailErr = nil
		}
		// Atomic fail-closed: reservation MUST stay intact on persistence failure.
		return err
	}
	k := receiptKey(res.Receipt)
	f.recoveryFailures = append(f.recoveryFailures, k+":"+cause.Error())
	f.decisions[k] = outcome
	delete(f.reservations, k)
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
		HostResources: func(_ context.Context, _ recordrelations.Request) ([]recordrelations.HostResourcesRow, error) {
			return nil, nil
		},
		SourceFiles: func(_ context.Context, _ recordrelations.Request) ([]recordrelations.SourceFilesRow, error) {
			return nil, nil
		},
		SourceLines: func(_ context.Context, _ recordrelations.Request) ([]recordrelations.SourceLinesRow, error) {
			return nil, nil
		},
		ScanRuns: func(_ context.Context, _ recordrelations.Request) ([]recordrelations.ScanRunsRow, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			out := make([]recordrelations.ScanRunsRow, len(f.scanRuns))
			copy(out, f.scanRuns)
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

func deferredResourceSpec() recordrelations.WriteSpec {
	return recordrelations.WriteSpec{
		Relation:      recordrelations.HostResources,
		Forms:         []recordrelations.WriteForm{recordrelations.WriteFormInsert},
		HostColumns:   []string{"id"},
		PermanentRows: true,
		IDColumn:      "id",
		Defaults:      map[string]any{"kind": "deferred", "status": "pending", "host_support": "supported", "connection_mode": "local", "access_policy": "open"},
		Settles:       recordrelations.SettleInvocationEnd,
		Effect:        recordrelations.EffectHostState,
		Service:       "deferred.Apply",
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
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	conn, err := OpenSession(t.Context(), Invocation{
		Args:               []string{recordsPath},
		Broker:             broker,
		Budget:             h,
		OperationID:        "tx-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
	}, false)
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
	if settler.applyCommitCalls != 0 {
		t.Fatalf("apply ran before COMMIT: %d", settler.applyCommitCalls)
	}
	rows := queryAll("SELECT finding_id, summary FROM shared_findings ORDER BY finding_id")
	if len(rows) != 1 || rows[0][0] != "f-1" || rows[0][1] != "s1" {
		t.Fatalf("staged read-back got %v, want [[f-1 s1]]", rows)
	}

	execNoRows("SAVEPOINT sp1")
	execNoRows("INSERT INTO shared_findings(summary, body, ref) VALUES ('s2', 'b2', 'r2')")
	execNoRows("ROLLBACK TO sp1")
	execNoRows("RELEASE sp1")

	rows = queryAll("SELECT finding_id, summary FROM shared_findings ORDER BY finding_id")
	if len(rows) != 1 || rows[0][0] != "f-1" {
		t.Fatalf("after ROLLBACK TO sp1 got %v, want only f-1", rows)
	}

	execNoRows("INSERT INTO shared_findings(summary, body, ref) VALUES ('s3', 'b3', 'r3')")
	execNoRows("COMMIT")

	if settler.applyCommitCalls != 1 || settler.approveCalls != 1 || settler.reserveCalls != 1 || settler.commitResCalls != 1 {
		t.Fatalf("unexpected settlement counts: approve=%d reserve=%d commitRes=%d apply=%d", settler.approveCalls, settler.reserveCalls, settler.commitResCalls, settler.applyCommitCalls)
	}
	if settler.heldDuringAppr {
		t.Fatal("reservation was held during Approve")
	}
	if len(settler.findings) != 2 || settler.findings[0].FindingId != "f-1" || settler.findings[1].FindingId != "f-3" {
		t.Fatalf("settled findings = %+v, want [f-1, f-3]", settler.findings)
	}

	execNoRows("BEGIN")
	execNoRows("INSERT INTO shared_findings(summary, body, ref) VALUES ('discarded', 'b', 'r')")
	execNoRows("ROLLBACK")
	if settler.applyCommitCalls != 1 || len(settler.findings) != 2 {
		t.Fatalf("ROLLBACK leaked staged row: applyCalls=%d findings=%+v", settler.applyCommitCalls, settler.findings)
	}
}

func TestRecordsTransactionShellRunAutocommitAndAttachedRecords(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	var out, stderr bytes.Buffer
	res, err := Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "INSERT INTO shared_findings(summary, body, ref) VALUES ('auto1', 'b1', 'r1'); SELECT finding_id, summary FROM shared_findings"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "run-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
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

	out.Reset()
	stderr.Reset()
	roRootBroker := &writableRecordsHost{testHost: h, readers: settler.readers(), forceReadOnlyMain: true}
	res, err = Run(t.Context(), Invocation{
		Args:               []string{mainPath, "ATTACH '" + recordsPath + "' AS records; INSERT INTO records.shared_findings(summary, body, ref) VALUES ('attached1', 'b2', 'r2')"},
		Broker:             roRootBroker,
		Budget:             h,
		OperationID:        "run-op-2",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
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

	_, err = Run(t.Context(), Invocation{
		Args:               []string{mainPath, "CREATE TABLE main.should_fail(x INT)"},
		Broker:             roRootBroker,
		Budget:             h,
		OperationID:        "run-op-3",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if Kind(err) != ReadOnly {
		t.Fatalf("root write in read-only session: kind=%q err=%v, want ReadOnly", Kind(err), err)
	}

	_, err = Run(t.Context(), Invocation{
		Args:        []string{recordsPath, "INSERT INTO shared_findings(summary, body, ref) VALUES ('no', 'no', 'no')"},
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
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	runSQL := func(spec recordrelations.WriteSpec, sql string) error {
		var out, stderr bytes.Buffer
		_, err := Run(t.Context(), Invocation{
			Args:                 []string{recordsPath, sql},
			Broker:               broker,
			Budget:               h,
			OperationID:          "refusal-op",
			SessionID:            "sess-1",
			SessionIncarnation:   "inc-1",
			Principal:            "worker-1",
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

	if err := runSQL(base, "CREATE TEMP TABLE t1(x TEXT); CREATE TEMP TABLE t2(x TEXT); CREATE TEMP TRIGGER ok_trig AFTER INSERT ON t1 BEGIN INSERT INTO t2 VALUES (NEW.x); END; INSERT INTO t1 VALUES ('ok')"); err != nil {
		t.Fatalf("TEMP trigger to TEMP table failed: %v", err)
	}
}

func TestRecordsTransactionCopyRefusalDiscardsOpenTxPreservesPriorCommit(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	conn, err := OpenSession(t.Context(), Invocation{
		Args:               []string{recordsPath},
		Broker:             broker,
		Budget:             h,
		OperationID:        "copy-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
	}, false)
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

	if err := exec("INSERT INTO shared_findings(summary, body, ref) VALUES ('before', 'b1', 'r1')"); err != nil {
		t.Fatalf("early commit: %v", err)
	}
	if len(settler.findings) != 1 {
		t.Fatalf("findings=%d, want 1", len(settler.findings))
	}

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
	if len(settler.findings) != 1 || settler.findings[0].Summary != "before" {
		t.Fatalf("findings after copy refusal = %+v, want only 'before'", settler.findings)
	}
}

func TestRecordsTransactionMixedCommitConsecutiveEndAndMultiConnectionGuest(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("id")
	specs := map[string]recordrelations.WriteSpec{
		"shared_findings": sharedFindingsSpec(),
		"host_resources":  deferredResourceSpec(),
	}

	// 1. Mixed commit (commit + invocation_end) in ONE transaction + later statement error:
	// commit part applies at COMMIT, reservation stays alive until invocation end,
	// and deferred part settles ONCE at actual invocation end even after a later error.
	var out, stderr bytes.Buffer
	res, err := Run(t.Context(), Invocation{
		Args: []string{recordsPath,
			"BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('c1', 'b1'); INSERT INTO host_resources(name) VALUES ('d1'); COMMIT; " +
				"INSERT INTO host_resources(name) VALUES ('d2'); " +
				"BEGIN; INSERT INTO host_resources(name) VALUES ('rolled-back'); ROLLBACK; " +
				"DELETE FROM shared_findings"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "mixed-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    specs,
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	if Kind(err) != PlanInvalid {
		t.Fatalf("expected trailing DELETE refusal PlanInvalid, got kind=%q err=%v", Kind(err), err)
	}
	// Commit 1 (mixed): ordinal 1; Commit 2 (end-only): ordinal 2! Distinct ordinals!
	if settler.applyCommitCalls != 1 || settler.applyDeferredCalls != 2 {
		t.Fatalf("mixed+end calls: applyCommit=%d applyDeferred=%d, want 1 and 2", settler.applyCommitCalls, settler.applyDeferredCalls)
	}
	if len(settler.findings) != 1 || settler.findings[0].Summary != "c1" {
		t.Fatalf("findings=%+v, want [c1]", settler.findings)
	}
	if len(settler.deferredApplied) != 2 || !strings.HasSuffix(settler.deferredApplied[0], ":d1") || !strings.HasSuffix(settler.deferredApplied[1], ":d2") {
		t.Fatalf("deferredApplied=%v, want d1 and d2 (not rolled-back)", settler.deferredApplied)
	}
	if len(settler.reservations) != 0 {
		t.Fatalf("reservations remaining after invocation end: %d, want 0", len(settler.reservations))
	}
	if len(res.RequestCommits) < 3 {
		t.Fatalf("RequestCommits=%+v, want commit + 2 deferred outcomes", res.RequestCommits)
	}

	// 2. Multi-connection guest close & reopen: Reader.Close MUST NOT settle deferred early;
	// consecutive end-only commits across conn1 and conn2 allocate unique ordinals 1 and 2;
	// host SettleInvocationEnd applies both once.
	cs := NewCopyState()
	conn1, err := OpenSession(t.Context(), Invocation{
		Args:               []string{recordsPath},
		Broker:             broker,
		Budget:             h,
		CopyState:          cs,
		OperationID:        "guest-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    specs,
		IDMinter:           minter,
		RequestSettler:     settler,
	}, false)
	if err != nil {
		t.Fatalf("OpenSession conn1: %v", err)
	}
	cur, err := conn1.Execute("INSERT INTO host_resources(name) VALUES ('guest-d1')", Parameters{})
	if err != nil {
		t.Fatalf("conn1 insert: %v", err)
	}
	_ = cur.Close()
	if err := conn1.Close(); err != nil {
		t.Fatalf("conn1.Close: %v", err)
	}
	// Reader.Close precedes invocation end: deferred MUST NOT have applied yet!
	if settler.applyDeferredCalls != 2 {
		t.Fatalf("Reader.Close settled invocation_end early: applyDeferredCalls=%d, want 2", settler.applyDeferredCalls)
	}

	conn2, err := OpenSession(t.Context(), Invocation{
		Args:               []string{recordsPath},
		Broker:             broker,
		Budget:             h,
		CopyState:          cs,
		OperationID:        "guest-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		WritableRecords:    specs,
		IDMinter:           minter,
		RequestSettler:     settler,
	}, false)
	if err != nil {
		t.Fatalf("OpenSession conn2: %v", err)
	}
	cur, err = conn2.Execute("INSERT INTO host_resources(name) VALUES ('guest-d2')", Parameters{})
	if err != nil {
		t.Fatalf("conn2 insert: %v", err)
	}
	_ = cur.Close()
	if err := conn2.Close(); err != nil {
		t.Fatalf("conn2.Close: %v", err)
	}
	pending := cs.RequestState().PendingDeferred()
	if len(pending) != 2 || pending[0].Receipt.Ordinal != 1 || pending[1].Receipt.Ordinal != 2 {
		t.Fatalf("pending deferred ordinals=%+v, want [1, 2]", pending)
	}
	outcomes, err := cs.RequestState().SettleInvocationEnd(t.Context(), settler)
	if err != nil || len(outcomes) != 2 {
		t.Fatalf("SettleInvocationEnd: outcomes=%+v err=%v, want 2 outcomes", outcomes, err)
	}
	if settler.applyDeferredCalls != 4 {
		t.Fatalf("applyDeferredCalls=%d, want 4", settler.applyDeferredCalls)
	}
}

func TestRecordsTransactionPayloadCodecAndReceiptConflictRejection(t *testing.T) {
	// 1. Established scalar codec: blob vs base64 text and int64 vs float64 never alias.
	r := CommitReceipt{SessionID: "s", SessionIncarnation: "i", Principal: "p", OperationID: "op", Ordinal: 1}
	_, dBlob, err := convertStagedMutations(r, []recordsql.StagedMutation{{Relation: "t", Op: recordsql.StagedInsert, Values: map[string]any{"v": []byte("abc")}}})
	if err != nil {
		t.Fatalf("blob digest: %v", err)
	}
	_, dText, err := convertStagedMutations(r, []recordsql.StagedMutation{{Relation: "t", Op: recordsql.StagedInsert, Values: map[string]any{"v": "YWJj"}}})
	if err != nil {
		t.Fatalf("text digest: %v", err)
	}
	if dBlob == dText {
		t.Fatalf("blob aliased base64 text: %s", dBlob)
	}
	_, dInt, err := convertStagedMutations(r, []recordsql.StagedMutation{{Relation: "t", Op: recordsql.StagedInsert, Values: map[string]any{"v": int64(1)}}})
	if err != nil {
		t.Fatalf("int digest: %v", err)
	}
	_, dFloat, err := convertStagedMutations(r, []recordsql.StagedMutation{{Relation: "t", Op: recordsql.StagedInsert, Values: map[string]any{"v": float64(1.0)}}})
	if err != nil {
		t.Fatalf("float digest: %v", err)
	}
	if dInt == dFloat {
		t.Fatalf("int64(1) aliased float64(1.0): %s", dInt)
	}

	// 2. Retry with identical payload/principal/incarnation succeeds idempotently
	// even under a genuine strictly monotonic ID minter; retry with changed
	// payload or different principal/incarnation fails with ErrOperationConflict.
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	monotonicMinter := newSequentialMinter("f")

	var out, stderr bytes.Buffer
	runWith := func(inc, principal, summary string) error {
		_, err := Run(t.Context(), Invocation{
			Args:               []string{recordsPath, fmt.Sprintf("INSERT INTO shared_findings(summary, body) VALUES ('%s', 'b')", summary)},
			Broker:             broker,
			Budget:             h,
			OperationID:        "idem-op-1",
			SessionID:          "sess-1",
			SessionIncarnation: inc,
			Principal:          principal,
			WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
			IDMinter:           monotonicMinter,
			RequestSettler:     settler,
			Stdout:             &out,
			Stderr:             &stderr,
		})
		return err
	}
	if err := runWith("inc-1", "worker-1", "exact"); err != nil {
		t.Fatalf("initial run: %v", err)
	}
	if err := runWith("inc-1", "worker-1", "exact"); err != nil {
		t.Fatalf("exact retry: %v", err)
	}
	if settler.applyCommitCalls != 1 {
		t.Fatalf("exact retry duplicated apply: %d", settler.applyCommitCalls)
	}
	if err := runWith("inc-1", "worker-1", "changed-payload"); !errors.Is(err, ErrOperationConflict) || Kind(err) != Stale {
		t.Fatalf("changed payload retry: kind=%q err=%v, want Stale/ErrOperationConflict", Kind(err), err)
	}
	if err := runWith("inc-1", "worker-2", "exact"); !errors.Is(err, ErrOperationConflict) || Kind(err) != Stale {
		t.Fatalf("wrong principal retry: kind=%q err=%v, want Stale/ErrOperationConflict", Kind(err), err)
	}
	if err := runWith("inc-2", "worker-1", "exact"); !errors.Is(err, ErrOperationConflict) || Kind(err) != Stale {
		t.Fatalf("wrong incarnation retry: kind=%q err=%v, want Stale/ErrOperationConflict", Kind(err), err)
	}
}

func TestRecordsTransactionPreparedAbortAndFailClosedRecovery(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
	minter := newSequentialMinter("f")

	// 1. Failure between ReserveAndValidate and SQLite commit (broker Publish fails on mixed root+records tx):
	// prepared reservation MUST be released, ApplyCommit MUST NOT run!
	broker.failPublish = errors.New("injected publish failure")
	var out, stderr bytes.Buffer
	_, err := Run(t.Context(), Invocation{
		Args:               []string{mainPath, "ATTACH '" + recordsPath + "' AS records; BEGIN; CREATE TABLE main.t1(x INT); INSERT INTO records.shared_findings(summary, body) VALUES ('never-applied', 'b'); COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "abort-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
		AdmitWrite:         func(context.Context, Write) error { return nil },
		WritableRecords:    map[string]recordrelations.WriteSpec{"shared_findings": sharedFindingsSpec()},
		IDMinter:           minter,
		RequestSettler:     settler,
		Stdout:             &out,
		Stderr:             &stderr,
	})
	broker.failPublish = nil
	if err == nil {
		t.Fatal("expected failure when broker Publish failed")
	}
	if settler.applyCommitCalls != 0 || settler.commitResCalls != 0 || len(settler.findings) != 0 {
		t.Fatalf("ApplyCommit/CommitReservation ran despite failed SQLite commit: commitRes=%d apply=%d findings=%d", settler.commitResCalls, settler.applyCommitCalls, len(settler.findings))
	}
	if len(settler.reservations) != 0 {
		t.Fatalf("prepared reservation leaked after failed commit: %d", len(settler.reservations))
	}

	// 2. Fail-closed RecoverReservations:
	// - ReservationPrepared (crash before SQLite commit) is discarded without applying.
	// - ReservationCommitted with ApplyCommit failure + transient RecordRecoveryFailureAndRelease error:
	//   MUST preserve the reservation intact, surface the error, and STILL recover unrelated committed reservation!
	rPrep := CommitReceipt{SessionID: "sess-1", SessionIncarnation: "inc-1", Principal: "w1", OperationID: "crash-prep", Ordinal: 1}
	rFail := CommitReceipt{SessionID: "sess-1", SessionIncarnation: "inc-1", Principal: "w1", OperationID: "crash-fail", Ordinal: 1}
	rGood := CommitReceipt{SessionID: "sess-1", SessionIncarnation: "inc-1", Principal: "w1", OperationID: "crash-good", Ordinal: 1}

	prep := approvedReservation(t, rPrep, []StagedMutation{{Relation: "shared_findings", Op: StagedInsert, Values: map[string]any{"finding_id": "prep-never", "summary": "prep", "body": "b"}}}, nil)
	failing := approvedReservation(t, rFail, []StagedMutation{{Relation: "shared_findings", Op: StagedInsert, Values: map[string]any{"finding_id": "fail-rec", "summary": "fail", "body": "b"}}}, nil)
	good := approvedReservation(t, rGood, nil, []StagedMutation{{Relation: "host_resources", Op: StagedInsert, Values: map[string]any{"id": "good-def", "name": "recovered"}}})
	rPrep, rFail, rGood = prep.Receipt, failing.Receipt, good.Receipt
	failing.Phase, failing.DeferredDone = ReservationCommitted, true
	good.Phase, good.CommitDone = ReservationCommitted, true
	for _, held := range []Reservation{prep, failing, good} {
		settler.reservations[receiptKey(held.Receipt)] = held
	}
	settler.applyCommitErr = errors.New("injected step-4 failure")
	settler.applyCommitErrOnce = true
	settler.recordFailErr = errors.New("transient outcome store error")
	settler.recordFailErrOnce = true

	scope := RecoveryScope{SessionID: "sess-1", OwnerID: "boot-2", Fence: "fence-1"}
	reports, recErr := RecoverReservations(t.Context(), settler, settler, scope)
	if recErr == nil {
		t.Fatal("expected surfaced recovery error when ApplyCommit and RecordRecoveryFailureAndRelease failed")
	}
	if len(reports) != 3 {
		t.Fatalf("reports=%d, want 3", len(reports))
	}
	// Prepared reservation was discarded without applying; good deferred reservation recovered;
	// failed reservation MUST STILL BE PRESERVED because RecordRecoveryFailureAndRelease failed!
	if _, stillHeld := settler.reservations[receiptKey(rFail)]; !stillHeld {
		t.Fatal("failed reservation was prematurely released after RecordRecoveryFailureAndRelease failed")
	}
	if _, prepHeld := settler.reservations[receiptKey(rPrep)]; prepHeld {
		t.Fatal("prepared reservation was not discarded")
	}
	if len(settler.findings) != 0 {
		t.Fatalf("prepared or failed commit leaked into findings: %+v", settler.findings)
	}
	if len(settler.deferredApplied) != 1 || settler.deferredApplied[0] != "good-def:recovered" {
		t.Fatalf("unrelated deferred reservation did not recover: %v", settler.deferredApplied)
	}

	// Second recovery attempt succeeds now that transient failure cleared.
	reports2, recErr2 := RecoverReservations(t.Context(), settler, settler, RecoveryScope{SessionID: "sess-1", OwnerID: "boot-2", Fence: "fence-2"})
	if recErr2 != nil || len(reports2) != 1 {
		t.Fatalf("second recovery: reports=%+v err=%v", reports2, recErr2)
	}
	if len(settler.findings) != 1 || settler.findings[0].FindingId != "fail-rec" {
		t.Fatalf("preserved reservation did not apply on retry: %+v", settler.findings)
	}
	if len(settler.reservations) != 0 {
		t.Fatalf("reservations remaining after second recovery: %d, want 0", len(settler.reservations))
	}
}

// approvedReservation builds the prepared reservation an approved batch leaves,
// with the digest its receipt was approved for.
func approvedReservation(t *testing.T, receipt CommitReceipt, commit, deferred []StagedMutation) Reservation {
	t.Helper()
	for i := range commit {
		commit[i].Settles = recordrelations.SettleCommit
	}
	for i := range deferred {
		deferred[i].Settles = recordrelations.SettleInvocationEnd
	}
	ids, digest, err := computeIntentAndIDs(receipt, slices.Concat(commit, deferred))
	testutil.FailErr(t, "approve "+receipt.OperationID, err)
	for i := range commit {
		commit[i].ID = ids[i]
	}
	for i := range deferred {
		deferred[i].ID = ids[len(commit)+i]
	}
	receipt.PayloadDigest = digest
	return Reservation{Receipt: receipt, Phase: ReservationPrepared, Mutations: commit, Deferred: deferred}
}

func TestRecordsTransactionUpdateDeleteStagedOnlyAndApprovalDecline(t *testing.T) {
	h := graphHost(t)
	settler := newFakeRequestSettler()
	broker := &writableRecordsHost{testHost: h, readers: settler.readers()}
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

	var out, stderr bytes.Buffer
	_, err := Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('v1', 'b1')"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "rw-op-1",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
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
		Args:               []string{recordsPath, "BEGIN; UPDATE shared_findings SET summary = 'v2' WHERE finding_id = 'f-1'; SELECT summary FROM shared_findings WHERE finding_id = 'f-1'; COMMIT"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "rw-op-2",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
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

	_, err = Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "DELETE FROM shared_findings WHERE finding_id = 'f-1'"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "rw-op-3",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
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

	settler.approveErr = fmt.Errorf("%w: user declined", ErrReviewDenied)
	_, err = Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('declined', 'b')"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "rw-op-4",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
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

	_, err = Run(t.Context(), Invocation{
		Args:            []string{recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('no-owner', 'b')"},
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

	settler.findings = append(settler.findings, recordrelations.SharedFindingsRow{FindingId: "existing", Seq: 1, Summary: "old", Body: "old", CreatedAt: "now"})
	stagedOnly := sharedFindingsSpec()
	stagedOnly.ReadBackStagedOnly = true
	out.Reset()
	_, err = Run(t.Context(), Invocation{
		Args:               []string{recordsPath, "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('new-only', 'b'); SELECT summary FROM shared_findings; ROLLBACK"},
		Broker:             broker,
		Budget:             h,
		OperationID:        "rw-op-6",
		SessionID:          "sess-1",
		SessionIncarnation: "inc-1",
		Principal:          "worker-1",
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
