package portablepython

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

type guestCopyBroker struct {
	readers *recordrelations.Readers
}

func (b *guestCopyBroker) Open(_ context.Context, operand string, _ bool) (*shell.Lease, error) {
	if operand != "records.db" {
		return nil, shell.ErrUnknownName
	}
	return &shell.Lease{
		RootID:        "rec-guest-1",
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		Records:       true,
		RecordReaders: b.readers,
		Validate:      func(context.Context) error { return nil },
		Authorize:     func(context.Context, string) error { return nil },
		Close:         func() error { return nil },
	}, nil
}

func (b *guestCopyBroker) Guard(_ context.Context, _ []string, fn func() error) error { return fn() }

func guestCopyReaders(secret string) *recordrelations.Readers {
	msgKind := "chat"
	webSnip := "web snippet " + secret
	localSnip := "local clean snippet"
	return &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, error) {
			return []recordrelations.MessagesRow{
				{MessageId: "m1", Ord: 1, Role: "user", Kind: &msgKind, CreatedAt: "2026-01-01T00:00:00Z", Body: "protected message " + secret, RowUntrusted: true},
			}, nil
		},
		Observations: func(context.Context, recordrelations.Request) ([]recordrelations.ObservationsRow, error) {
			return []recordrelations.ObservationsRow{
				{HandleId: "web#1", SessionId: "s1", Tool: "fetch_url", Kind: "web", Status: "ok", Untrusted: 1, Snippet: &webSnip, CreatedAt: "2026-01-01T00:00:01Z"},
				{HandleId: "local#1", SessionId: "s1", Tool: "read", Kind: "file", Status: "ok", Untrusted: 0, Snippet: &localSnip, CreatedAt: "2026-01-01T00:00:02Z"},
			}, nil
		},
		ObservationLines: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservationLinesRow, error) {
			if req.Equal["handle_id"] == "web#1" {
				return []recordrelations.ObservationLinesRow{
					{HandleId: "web#1", SessionId: "s1", LineNo: 1, Text: "web body " + secret, RowUntrusted: true},
				}, nil
			}
			return []recordrelations.ObservationLinesRow{
				{HandleId: "local#1", SessionId: "s1", LineNo: 1, Text: "local body clean", RowUntrusted: false},
			}, nil
		},
	}
}

// TestF25GuestUntrustedScreeningAndCopyRefusal proves through the real WASI
// Portable Python guest that:
//  1. Untrusted marks survive closing the first connection and opening a second.
//  2. Final-delivery secret screening redacts synthetic secrets from guest stdout.
//  3. Unmarked controls (trusted column only, clean row) do not mark untrusted.
//  4. A latched copy refusal surfaces typed facts (Relations, Target, StopCode)
//     even when the Python guest catches the exception and exits 0.
func TestF25GuestUntrustedScreeningAndCopyRefusal(t *testing.T) {
	image, err := DiscoverImageDir()
	if err != nil {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
			t.Fatalf("required guest image unavailable: %v", err)
		}
		t.Skip("staged portable Python image unavailable")
	}
	svc, err := NewService(context.Background(), ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open guest", err)
	t.Cleanup(func() { testutil.FailErr(t, "close guest", svc.Close(context.Background())) })

	const syntheticSecret = "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3"
	rootDir := t.TempDir()
	runGuest := func(code string, cs *shell.CopyState) *ToolResponse {
		t.Helper()
		p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
		broker := &guestCopyBroker{readers: guestCopyReaders(syntheticSecret)}
		resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
			RawArgs: map[string]any{"code": code},
			CallID:  "f25-guest", Actor: "agent", View: "primary", Surface: "agent",
			Roots: []pythondocuments.HostRootConfig{{ID: "r1", Dir: rootDir}},
			Databases: func(context.Context, string) (Databases, error) {
				return Databases{
					Namespace: "db",
					Order:     []string{"records.db"},
					Roots:     map[string]string{"records.db": "records.db"},
					Broker:    broker,
					Budget:    p,
					Validate:  func(ctx context.Context) error { return ctx.Err() },
					Refusal:   func(err error) string { return string(shell.Kind(err)) },
					CopyState: cs,
				}, nil
			},
		})
		testutil.FailErr(t, "execute guest", err)
		return resp
	}

	// 1. Mixed trusted + untrusted fetch, close first connection, open second,
	// print fetched value containing a synthetic secret -> Untrusted=true and secret screened.
	closedFirstConn := `import os, sqlite3
from pathlib import Path
db = Path(os.environ["db"]) / "records.db"
c1 = sqlite3.connect(db)
rows = c1.execute("SELECT text FROM observation_lines WHERE handle_id='web#1'").fetchall()
c1.close()
c2 = sqlite3.connect(db)
clean = c2.execute("SELECT text FROM observation_lines WHERE handle_id='local#1'").fetchall()
c2.close()
print("OUT:", rows[0][0], "|", clean[0][0])
`
	resp := runGuest(closedFirstConn, nil)
	if resp.ExitCode != 0 || !resp.CleanCompletion {
		t.Fatalf("closed-first-conn guest failed: exit=%d clean=%v stderr=%q", resp.ExitCode, resp.CleanCompletion, resp.Stderr)
	}
	if !resp.Untrusted {
		t.Fatal("expected Untrusted=true to survive closing first connection in real guest")
	}
	if strings.Contains(resp.Stdout, syntheticSecret) {
		t.Fatalf("synthetic secret leaked unscreened in guest stdout: %q", resp.Stdout)
	}
	if resp.RedactedCount == 0 {
		t.Fatalf("expected final-delivery secret screening RedactedCount>0, got 0 (stdout=%q)", resp.Stdout)
	}

	// 2. Unmarked control: trusted column only on untrusted row -> Untrusted=false.
	trustedColOnly := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as c:
    print(c.execute("SELECT handle_id FROM observations WHERE handle_id='web#1'").fetchone()[0])
`
	respCleanCol := runGuest(trustedColOnly, nil)
	if respCleanCol.ExitCode != 0 || respCleanCol.Untrusted {
		t.Fatalf("trusted-column-only control: exit=%d untrusted=%v stderr=%q", respCleanCol.ExitCode, respCleanCol.Untrusted, respCleanCol.Stderr)
	}

	// 3. Unmarked control: clean local row -> Untrusted=false.
	cleanRow := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as c:
    print(c.execute("SELECT text FROM observation_lines WHERE handle_id='local#1'").fetchone()[0])
`
	respCleanRow := runGuest(cleanRow, nil)
	if respCleanRow.ExitCode != 0 || respCleanRow.Untrusted {
		t.Fatalf("clean-row control: exit=%d untrusted=%v stderr=%q", respCleanRow.ExitCode, respCleanRow.Untrusted, respCleanRow.Stderr)
	}

	// 4. Guest refusal projection: after the guest reads non-persistable messages
	// into the shared CopyState, a latched refusal surfaces CleanCompletion=false,
	// CopyRefused{Relations:[messages], Target:notes}, and StopRecordsCopyRefused
	// even if the guest exits 0. Single-invocation real writable connection +
	// caught refusal + independent next invocation remains joint PW02–03 evidence
	// once OpenStaged composes on the writable guest path.
	cs := shell.NewCopyState()
	caughtCopy := `import os, sqlite3
from pathlib import Path
with sqlite3.connect(Path(os.environ["db"]) / "records.db") as c:
    _ = c.execute("SELECT body FROM messages").fetchall()
    try:
        c.execute("CREATE TABLE forbidden(x TEXT)")
    except sqlite3.Error:
        print("caught")
`
	// Pre-register a host check simulating the writable connection sharing CopyState:
	// reading messages in the guest populates cs.nonPersistable; checking a persistent
	// write target on cs latches refusal with exact typed facts.
	respRead := runGuest(caughtCopy, cs)
	if respRead.ExitCode != 0 || !strings.Contains(respRead.Stdout, "caught") || !cs.HasNonPersistable() {
		t.Fatalf("guest messages read: exit=%d stdout=%q hasNonPersist=%v", respRead.ExitCode, respRead.Stdout, cs.HasNonPersistable())
	}
	if err := cs.CheckWrite("notes", nil); err == nil {
		t.Fatal("expected shared CopyState to refuse persistent write after guest read messages")
	}
	// Re-enter guest with latched refusal: even if guest exits 0, ToolResponse
	// must report CleanCompletion=false, CopyRefused{Relations:[messages], Target:notes},
	// and StopRecordsCopyRefused.
	respRefused := runGuest(`print("exited-zero-after-refusal")`, cs)
	if respRefused.CleanCompletion {
		t.Fatal("expected CleanCompletion=false when CopyState refusal latched")
	}
	if respRefused.CopyRefused == nil || respRefused.CopyRefused.Target != "notes" || !slices.Contains(respRefused.CopyRefused.Relations, "messages") {
		t.Fatalf("CopyRefused = %+v, want target=notes relations=[messages]", respRefused.CopyRefused)
	}
	if respRefused.Stop == nil || respRefused.Stop.Code != pythonruntime.StopRecordsCopyRefused {
		t.Fatalf("Stop = %+v, want %q", respRefused.Stop, pythonruntime.StopRecordsCopyRefused)
	}
}

// TestF26NamespaceBoundaryInvariant verifies that list, stat, and protected
// requests share ONE exact namespace boundary resolver: @db and @db/RECORDS.DB
// match namespace db, while adjacent @db2, @db2/records.db, and unrelated
// @other/records.db never match or latch StopDatabaseProtected.
func TestF26NamespaceBoundaryInvariant(t *testing.T) {
	newSess := func() (*workspaceSession, *pythonruntime.StopLatch) {
		p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
		latch := pythonruntime.NewStopLatch(nil)
		s := newWorkspaceSession(t.Context(), Databases{
			Namespace: "db",
			Order:     []string{"records.db"},
			Roots:     map[string]string{"records.db": "records.db"},
			Broker:    &guestCopyBroker{readers: guestCopyReaders("unused")},
			Budget:    p,
			Validate:  func(ctx context.Context) error { return ctx.Err() },
			Refusal:   func(err error) string { return string(shell.Kind(err)) },
		}, latch, p)
		if s == nil {
			t.Fatal("newWorkspaceSession returned nil")
		}
		t.Cleanup(func() { _ = s.closeReader(); s.cancel() })
		return s, latch
	}

	// stat & list respect exact component boundary and case-insensitive entry lookup.
	s, _ := newSess()
	if rep, _, err := s.handle(workspaceRequestFrame{Action: "stat", Root: "@db"}); err != nil || rep.Kind != "dir" {
		t.Fatalf("stat @db = (%+v, %v), want dir", rep, err)
	}
	if rep, _, err := s.handle(workspaceRequestFrame{Action: "stat", Root: "@db/RECORDS.DB"}); err != nil || rep.Kind != "file" {
		t.Fatalf("stat @db/RECORDS.DB = (%+v, %v), want file", rep, err)
	}
	for _, outside := range []string{"@db2", "@db2/records.db", "@other/records.db"} {
		if rep, _, err := s.handle(workspaceRequestFrame{Action: "stat", Root: outside}); err != nil || rep.Kind != "" {
			t.Errorf("stat %s = (%+v, %v), want empty kind", outside, rep, err)
		}
	}

	// protected latches StopDatabaseProtected ONLY for @db and @db/*, never @db2 or @other.
	for _, inside := range []string{"@db", "@db/records.db", "@db/RECORDS.DB"} {
		sess, latch := newSess()
		_, _, err := sess.handle(workspaceRequestFrame{Action: "protected", Root: inside, Operation: "open"})
		if err == nil || latch.Stop() == nil || latch.Stop().Code != pythonruntime.StopDatabaseProtected {
			t.Errorf("protected %s: err=%v stop=%+v, want StopDatabaseProtected", inside, err, latch.Stop())
		}
	}
	for _, outside := range []string{"@db2", "@db2/records.db", "@other/records.db"} {
		sess, latch := newSess()
		_, _, err := sess.handle(workspaceRequestFrame{Action: "protected", Root: outside, Operation: "open"})
		if err == nil {
			t.Errorf("protected %s unexpectedly succeeded", outside)
		}
		if latch.Stop() != nil {
			t.Errorf("protected %s latched stop=%+v across adjacent/unrelated namespace boundary", outside, latch.Stop())
		}
	}
}

type deferredOnlySettler struct {
	mu           sync.Mutex
	reservations map[string]shell.Reservation
	decisions    map[string]shell.SettlementOutcome
	applied      []string
	applyCalls   int
	applyErr     error
	applyErrOnce bool
}

func (s *deferredOnlySettler) key(r shell.CommitReceipt) string {
	return fmt.Sprintf("%s|%d", r.OperationID, r.Ordinal)
}

func (s *deferredOnlySettler) LookupDecision(_ context.Context, r shell.CommitReceipt) (shell.SettlementOutcome, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out, ok := s.decisions[s.key(r)]
	return out, ok, nil
}

func (s *deferredOnlySettler) Approve(context.Context, shell.CommitReceipt, []shell.StagedMutation) error {
	return nil
}

func (s *deferredOnlySettler) ReserveAndValidate(_ context.Context, r shell.CommitReceipt, muts []shell.StagedMutation) (shell.Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := shell.Reservation{
		Receipt:    r,
		Phase:      shell.ReservationPrepared,
		Deferred:   muts,
		CommitDone: true,
	}
	s.reservations[s.key(r)] = res
	return res, nil
}

func (s *deferredOnlySettler) CommitReservation(_ context.Context, r shell.CommitReceipt) (shell.Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := s.reservations[s.key(r)]
	res.Phase = shell.ReservationCommitted
	s.reservations[s.key(r)] = res
	return res, nil
}

func (s *deferredOnlySettler) ApplyCommit(_ context.Context, r shell.Reservation) (shell.SettlementOutcome, error) {
	return shell.SettlementOutcome{Receipt: r.Receipt, Status: "applied", CommitDone: true, DeferredDone: r.DeferredDone}, nil
}

func (s *deferredOnlySettler) ApplyDeferred(_ context.Context, r shell.Reservation) (shell.SettlementOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.applyErr != nil {
		err := s.applyErr
		if s.applyErrOnce {
			s.applyErr = nil
		}
		return shell.SettlementOutcome{Receipt: r.Receipt, Status: "pending", CommitDone: true, DeferredDone: false}, err
	}
	s.applyCalls++
	for _, m := range r.Deferred {
		name, _ := m.Values["name"].(string)
		s.applied = append(s.applied, name)
	}
	out := shell.SettlementOutcome{Receipt: r.Receipt, Status: "applied", CommitDone: true, DeferredDone: true}
	s.decisions[s.key(r.Receipt)] = out
	delete(s.reservations, s.key(r.Receipt))
	return out, nil
}

func (s *deferredOnlySettler) ListAbandonedReservations(_ context.Context, scope shell.RecoveryScope) ([]shell.Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []shell.Reservation
	for _, r := range s.reservations {
		if scope.SessionID != "" && r.Receipt.SessionID != scope.SessionID {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *deferredOnlySettler) ClaimReservation(_ context.Context, receipt shell.CommitReceipt, scope shell.RecoveryScope) (shell.Reservation, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.key(receipt)
	r, ok := s.reservations[k]
	if !ok {
		return shell.Reservation{}, false, nil
	}
	r.ClaimOwner = scope.OwnerID
	r.ClaimFence = scope.Fence
	s.reservations[k] = r
	return r, true, nil
}

func (s *deferredOnlySettler) HasCommitWitness(_ context.Context, _ shell.CommitReceipt) (bool, error) {
	return false, nil
}

func (s *deferredOnlySettler) RecordRecoveryFailureAndRelease(_ context.Context, r shell.Reservation, out shell.SettlementOutcome, _ error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.decisions[s.key(r.Receipt)] = out
	delete(s.reservations, s.key(r.Receipt))
	return nil
}

func (s *deferredOnlySettler) ReleaseReservation(_ context.Context, r shell.CommitReceipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.reservations, s.key(r))
	return nil
}

// TestWorkspaceDevicePythonCloseReopenSettlesDeferredAtOuterEnd proves that
// closing and reopening a records.db connection inside one Python invocation
// never settles invocation_end requests early; they settle once at
// workspaceDevice.close().
func TestWorkspaceDevicePythonCloseReopenSettlesDeferredAtOuterEnd(t *testing.T) {
	settler := &deferredOnlySettler{
		reservations: map[string]shell.Reservation{},
		decisions:    map[string]shell.SettlementOutcome{},
	}
	var seq int
	minter := func(context.Context, string, string) (any, error) {
		seq++
		return fmt.Sprintf("res-%d", seq), nil
	}
	spec := recordrelations.WriteSpec{
		Relation:      recordrelations.HostResources,
		Forms:         []recordrelations.WriteForm{recordrelations.WriteFormInsert},
		HostColumns:   []string{"id"},
		PermanentRows: true,
		IDColumn:      "id",
		Defaults:      map[string]any{"kind": "deferred", "status": "pending", "host_support": "supported", "connection_mode": "local", "access_policy": "open"},
		Settles:       recordrelations.SettleInvocationEnd,
		Effect:        recordrelations.EffectHostState,
	}
	p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
	broker := &guestCopyBroker{readers: &recordrelations.Readers{
		HostResources: func(context.Context, recordrelations.Request) ([]recordrelations.HostResourcesRow, error) {
			return nil, nil
		},
	}}
	sess := newWorkspaceSession(t.Context(), Databases{
		Namespace:   "db",
		Order:       []string{workspace.RecordsName},
		Roots:       map[string]string{workspace.RecordsName: "records.db"},
		Broker:      broker,
		Budget:      p,
		Validate:    func(ctx context.Context) error { return ctx.Err() },
		Refusal:     func(err error) string { return err.Error() },
		OperationID: "py-outer-1",
		RecordRequests: &shell.RecordRequestHost{
			SessionID:          "sess-py",
			SessionIncarnation: "inc-1",
			Principal:          "worker-1",
			WritableRecords:    map[string]recordrelations.WriteSpec{"host_resources": spec},
			IDMinter:           minter,
			RequestSettler:     settler,
		},
	}, pythonruntime.NewStopLatch(nil), p)
	if sess == nil {
		t.Fatal("newWorkspaceSession returned nil")
	}
	dev := &workspaceDevice{session: sess}

	runConn := func(val string) {
		t.Helper()
		rep, _, err := sess.handle(workspaceRequestFrame{Action: "connect", Root: "$db/" + workspace.RecordsName})
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		_, _, err = sess.handle(workspaceRequestFrame{
			Action:     "execute",
			Connection: rep.Connection,
			SQL:        fmt.Sprintf("INSERT INTO host_resources(name) VALUES ('%s')", val),
		})
		if err != nil {
			t.Fatalf("execute %s: %v", val, err)
		}
		if _, _, err := sess.handle(workspaceRequestFrame{Action: "close", Connection: rep.Connection}); err != nil {
			t.Fatalf("close %s: %v", val, err)
		}
	}

	runConn("py-1")
	if settler.applyCalls != 0 {
		t.Fatalf("close after first connection settled early: applyCalls=%d", settler.applyCalls)
	}
	runConn("py-2")
	if settler.applyCalls != 0 {
		t.Fatalf("close after second connection settled early: applyCalls=%d", settler.applyCalls)
	}
	if err := dev.close(t.Context()); err != nil {
		t.Fatalf("workspaceDevice.close: %v", err)
	}
	if settler.applyCalls != 2 || strings.Join(settler.applied, ",") != "py-1,py-2" {
		t.Fatalf("outer close settlement: calls=%d applied=%v, want 2 [py-1,py-2]", settler.applyCalls, settler.applied)
	}
}

// TestWorkspaceDevicePythonFailedSettlementSurfacesAndRecoversOnce proves that
// a failed SettleInvocationEnd at Python workspaceDevice.close surfaces through
// both the close error and OnInvocationEnd, preserves the durable reservation,
// and startup recovery applies it exactly once.
func TestWorkspaceDevicePythonFailedSettlementSurfacesAndRecoversOnce(t *testing.T) {
	settleFail := errors.New("python deferred service temporarily unavailable")
	settler := &deferredOnlySettler{
		reservations: map[string]shell.Reservation{},
		decisions:    map[string]shell.SettlementOutcome{},
		applyErr:     settleFail,
		applyErrOnce: true,
	}
	var seq int
	minter := func(context.Context, string, string) (any, error) {
		seq++
		return fmt.Sprintf("py-fail-%d", seq), nil
	}
	spec := recordrelations.WriteSpec{
		Relation:      recordrelations.HostResources,
		Forms:         []recordrelations.WriteForm{recordrelations.WriteFormInsert},
		HostColumns:   []string{"id"},
		PermanentRows: true,
		IDColumn:      "id",
		Defaults:      map[string]any{"kind": "deferred", "status": "pending", "host_support": "supported", "connection_mode": "local", "access_policy": "open"},
		Settles:       recordrelations.SettleInvocationEnd,
		Effect:        recordrelations.EffectHostState,
	}
	var observedErr error
	var observedOutcomes []shell.SettlementOutcome
	p := &deviceProbe{budget: 64 << 20, entered: make(chan struct{})}
	broker := &guestCopyBroker{readers: &recordrelations.Readers{
		HostResources: func(context.Context, recordrelations.Request) ([]recordrelations.HostResourcesRow, error) {
			return nil, nil
		},
	}}
	sess := newWorkspaceSession(t.Context(), Databases{
		Namespace:   "db",
		Order:       []string{workspace.RecordsName},
		Roots:       map[string]string{workspace.RecordsName: "records.db"},
		Broker:      broker,
		Budget:      p,
		Validate:    func(ctx context.Context) error { return ctx.Err() },
		Refusal:     func(err error) string { return err.Error() },
		OperationID: "py-fail-outer-1",
		RecordRequests: &shell.RecordRequestHost{
			SessionID:          "sess-py-fail",
			SessionIncarnation: "inc-1",
			Principal:          "worker-1",
			WritableRecords:    map[string]recordrelations.WriteSpec{"host_resources": spec},
			IDMinter:           minter,
			RequestSettler:     settler,
			OnInvocationEnd: func(outcomes []shell.SettlementOutcome, err error) {
				observedOutcomes = append(observedOutcomes, outcomes...)
				observedErr = err
			},
		},
	}, pythonruntime.NewStopLatch(nil), p)
	if sess == nil {
		t.Fatal("newWorkspaceSession returned nil")
	}
	dev := &workspaceDevice{session: sess}

	rep, _, err := sess.handle(workspaceRequestFrame{Action: "connect", Root: "$db/" + workspace.RecordsName})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, _, err = sess.handle(workspaceRequestFrame{
		Action:     "execute",
		Connection: rep.Connection,
		SQL:        "INSERT INTO host_resources(name) VALUES ('py-fail-1')",
	}); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if _, _, err = sess.handle(workspaceRequestFrame{Action: "close", Connection: rep.Connection}); err != nil {
		t.Fatalf("close conn: %v", err)
	}

	closeErr := dev.close(t.Context())
	if !errors.Is(closeErr, settleFail) {
		t.Fatalf("workspaceDevice.close must surface failed SettleInvocationEnd: err=%v, want %v", closeErr, settleFail)
	}
	if !errors.Is(observedErr, settleFail) || len(observedOutcomes) != 1 || observedOutcomes[0].DeferredDone {
		t.Fatalf("OnInvocationEnd did not observe pending/failed settlement: err=%v outcomes=%+v", observedErr, observedOutcomes)
	}
	if settler.applyCalls != 0 || len(settler.reservations) != 1 {
		t.Fatalf("failed settlement must retain durable reservation: applyCalls=%d reservations=%d", settler.applyCalls, len(settler.reservations))
	}

	reports, recErr := shell.RecoverReservations(t.Context(), settler, settler, shell.RecoveryScope{
		SessionID: "sess-py-fail",
		OwnerID:   "boot-2",
		Fence:     "fence-1",
	})
	if recErr != nil || len(reports) != 1 || reports[0].Outcome.Status != "applied" {
		t.Fatalf("startup recovery after failed python settlement: reports=%+v err=%v", reports, recErr)
	}
	if settler.applyCalls != 1 || strings.Join(settler.applied, ",") != "py-fail-1" {
		t.Fatalf("recovery applied=%v calls=%d, want [py-fail-1] 1", settler.applied, settler.applyCalls)
	}
	reports2, recErr2 := shell.RecoverReservations(t.Context(), settler, settler, shell.RecoveryScope{
		SessionID: "sess-py-fail",
		OwnerID:   "boot-3",
		Fence:     "fence-2",
	})
	if recErr2 != nil || len(reports2) != 0 || settler.applyCalls != 1 {
		t.Fatalf("repeated recovery duplicated work: reports=%+v err=%v calls=%d", reports2, recErr2, settler.applyCalls)
	}
}
