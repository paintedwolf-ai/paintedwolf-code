package coordinationrecords

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type f25StaticSource struct{}

func (f25StaticSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{
		ID:            "snap-f25",
		ContentDigest: "digest-f25",
		Tables: map[string][][]any{
			"snapshot": {{int64(relation.SchemaVersion), "snap-f25", "root", nil, int64(0)}},
			"coverage": {},
		},
	}, nil
}

type f25Budget struct{}

func (f25Budget) Reserve(context.Context, string, int64) (func(), error) { return func() {}, nil }

type f25Broker struct {
	rootPath string
	readers  *recordrelations.Readers
	newDB    bool
}

func (b *f25Broker) Open(_ context.Context, operand string, readonly bool) (*shell.Lease, error) {
	if operand == "records.db" {
		return &shell.Lease{
			RootID:        "rec-f25",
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
	return &shell.Lease{
		RootID:        "root-f25",
		Path:          b.rootPath,
		ReadOnly:      readonly,
		New:           b.newDB,
		Source:        f25StaticSource{},
		RecordReaders: b.readers,
		Acquire:       func(context.Context) (func(), error) { return func() {}, nil },
		Publish:       func(_ context.Context, _ int64, commit func() error) error { return commit() },
		Initialized: func(context.Context) error {
			b.newDB = false
			return nil
		},
		Validate:  func(context.Context) error { return nil },
		Authorize: func(context.Context, string) error { return nil },
		Close:     func() error { return nil },
	}, nil
}

func (b *f25Broker) Guard(_ context.Context, _ []string, fn func() error) error { return fn() }

func (b *f25Broker) Publish(_ context.Context, _ []string, fn func() error) error { return fn() }

// TestSharedFindingsTransactionBoundariesF25 satisfies Decision 189's joint
// F25 proof on a real SQLite findings.SQLStore: shared_findings staged through
// the real shell transaction path at COMMIT, SAVEPOINT ROLLBACK, ROLLBACK,
// validation refusal, and CopyState refusal boundaries, verified via a second
// open peer connection.
func TestSharedFindingsTransactionBoundariesF25(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "f25.db")
	testdbseed.InsertSession(t, sqlDB, "sess-f25", testdbseed.DefaultProjectID)
	store := findings.NewSQLStore(sqlDB)
	outbox := eventoutbox.New(sqlDB, events.NewMemoryHub())
	store.SetEventOutbox(outbox)

	readers := &recordrelations.Readers{
		Messages: func(context.Context, recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
			return []recordrelations.MessagesRow{{
				MessageId: "m-1", Ord: 1, Role: "user", CreatedAt: "2026-12-22T00:00:00Z", SourceSeq: 1, Body: "private transcript", RowUntrusted: true,
			}}, nil, nil
		},
	}
	Bind(readers, Deps{RootSessionID: "sess-f25", Findings: store})

	broker := &f25Broker{
		rootPath: filepath.Join(t.TempDir(), "root.db"),
		readers:  readers,
		newDB:    true,
	}

	fs := NewFindingsSettlement(FindingsSettlementConfig{
		ReceiptID:     "rcpt-f25",
		ProjectID:     testdbseed.DefaultProjectID,
		RootSessionID: "sess-f25",
		WorkerID:      "worker-a",
		Mode:          GroundingBlock,
		ObservedRef:   func(_ context.Context, ref string) bool { return ref == "src/seen.go" },
		AuditFinding:  func(context.Context, string, string) error { return nil },
		Applier:       store,
	})

	peerConn, err := shell.OpenReader(t.Context(), shell.Invocation{
		Args:   []string{"records.db"},
		Broker: broker,
		Budget: f25Budget{},
	})
	if err != nil {
		t.Fatalf("open peer conn: %v", err)
	}
	defer func() { _ = peerConn.Close() }()

	countPeerFindings := func() int64 {
		t.Helper()
		cur, err := peerConn.Execute("SELECT count(*) FROM shared_findings", shell.Parameters{})
		if err != nil {
			t.Fatalf("peer query: %v", err)
		}
		defer func() { _ = cur.Close() }()
		row, err := cur.Next()
		if err != nil || len(row) != 1 {
			t.Fatalf("peer fetch: row=%v err=%v", row, err)
		}
		n, _ := row[0].(int64)
		return n
	}

	cs := shell.NewCopyState()
	writerConn, err := shell.OpenSession(t.Context(), shell.Invocation{
		Args:             []string{"root.db"},
		Broker:           broker,
		Budget:           f25Budget{},
		OperationID:      "op-f25",
		CopyState:        cs,
		AdmitWrite:       func(context.Context, shell.Write) error { return nil },
		ValidateRequests: fs.Validate,
		ApplyRequests:    fs.Apply,
	}, false)
	if err != nil {
		t.Fatalf("open writer conn: %v", err)
	}
	defer func() { _ = writerConn.Close() }()

	// 1. BEGIN + SAVEPOINT + ROLLBACK TO s1 + COMMIT: peer sees 0 before COMMIT, 1 after COMMIT.
	if _, err := writerConn.Execute("BEGIN", shell.Parameters{}); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	if err := writerConn.StageHostRequest(shell.HostRequest{
		Table:   "shared_findings",
		Columns: []string{"summary", "ref"},
		Payload: map[string]any{"summary": "committed finding", "ref": "src/seen.go"},
	}); err != nil {
		t.Fatalf("stage finding 1: %v", err)
	}
	if _, err := writerConn.Execute("SAVEPOINT s1", shell.Parameters{}); err != nil {
		t.Fatalf("SAVEPOINT s1: %v", err)
	}
	if err := writerConn.StageHostRequest(shell.HostRequest{
		Table:   "shared_findings",
		Columns: []string{"summary", "ref"},
		Payload: map[string]any{"summary": "rolled back savepoint", "ref": "src/seen.go"},
	}); err != nil {
		t.Fatalf("stage finding 2: %v", err)
	}
	if _, err := writerConn.Execute("ROLLBACK TO s1", shell.Parameters{}); err != nil {
		t.Fatalf("ROLLBACK TO s1: %v", err)
	}
	if got := countPeerFindings(); got != 0 {
		t.Fatalf("peer saw %d uncommitted findings before COMMIT, want 0", got)
	}
	if _, err := writerConn.Execute("COMMIT", shell.Parameters{}); err != nil {
		t.Fatalf("COMMIT: %v", err)
	}
	if got := countPeerFindings(); got != 1 {
		t.Fatalf("peer saw %d findings after COMMIT, want 1", got)
	}

	// 2. Explicit ROLLBACK discards staged finding; peer still sees 1.
	if _, err := writerConn.Execute("BEGIN", shell.Parameters{}); err != nil {
		t.Fatalf("BEGIN 2: %v", err)
	}
	if err := writerConn.StageHostRequest(shell.HostRequest{
		Table:   "shared_findings",
		Columns: []string{"summary", "ref"},
		Payload: map[string]any{"summary": "rolled back tx", "ref": "src/seen.go"},
	}); err != nil {
		t.Fatalf("stage finding 3: %v", err)
	}
	if _, err := writerConn.Execute("ROLLBACK", shell.Parameters{}); err != nil {
		t.Fatalf("ROLLBACK: %v", err)
	}
	if got := countPeerFindings(); got != 1 {
		t.Fatalf("peer saw %d findings after ROLLBACK, want 1", got)
	}

	// 3. Validation refusal (unobserved ref) refuses whole commit; peer still sees 1.
	if _, err := writerConn.Execute("BEGIN", shell.Parameters{}); err != nil {
		t.Fatalf("BEGIN 3: %v", err)
	}
	if err := writerConn.StageHostRequest(shell.HostRequest{
		Table:   "shared_findings",
		Columns: []string{"summary", "ref"},
		Payload: map[string]any{"summary": "valid earlier row", "ref": "src/seen.go"},
	}); err != nil {
		t.Fatalf("stage valid row: %v", err)
	}
	if err := writerConn.StageHostRequest(shell.HostRequest{
		Table:   "shared_findings",
		Columns: []string{"summary", "ref"},
		Payload: map[string]any{"summary": "unobserved row", "ref": "src/unseen.go"},
	}); err != nil {
		t.Fatalf("stage unobserved row: %v", err)
	}
	_, err = writerConn.Execute("COMMIT", shell.Parameters{})
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != policycode.FindingUngrounded {
		t.Fatalf("COMMIT with unobserved ref: err=%v, want FINDING_UNGROUNDED", err)
	}
	_, _ = writerConn.Execute("ROLLBACK", shell.Parameters{})
	if got := countPeerFindings(); got != 1 {
		t.Fatalf("peer saw %d findings after refused commit, want 1", got)
	}

	// 4. CopyState refusal after non-persistable read refuses staging shared_findings.
	readConn, err := shell.OpenReader(t.Context(), shell.Invocation{
		Args:      []string{"records.db"},
		Broker:    broker,
		Budget:    f25Budget{},
		CopyState: cs,
	})
	if err != nil {
		t.Fatalf("open readConn: %v", err)
	}
	cur, err := readConn.Execute("SELECT body FROM messages", shell.Parameters{})
	if err != nil {
		t.Fatalf("read messages: %v", err)
	}
	_, _ = cur.Next()
	_ = cur.Close()
	_ = readConn.Close()

	err = writerConn.StageHostRequest(shell.HostRequest{
		Table:   "shared_findings",
		Columns: []string{"summary", "ref"},
		Payload: map[string]any{"summary": "leaked", "ref": "src/seen.go"},
	})
	if shell.Kind(err) != shell.RecordsCopyRefused {
		t.Fatalf("StageHostRequest after non-persistable read: kind=%q err=%v, want %q", shell.Kind(err), err, shell.RecordsCopyRefused)
	}
	if got := countPeerFindings(); got != 1 {
		t.Fatalf("peer saw %d findings after copy refusal, want 1", got)
	}
}
