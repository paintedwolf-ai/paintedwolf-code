package pythonevidence_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/httpevidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func openReceiptTestDB(t *testing.T, dbPath string) (*db.Store, *pythonevidence.SQLReceiptStore) {
	t.Helper()
	store := testdbfixture.OpenPath(t, dbPath)
	return store, pythonevidence.NewSQLReceiptStore(store)
}

func seedTestSession(t *testing.T, store *db.Store) *wire.Session {
	t.Helper()
	ctx := t.Context()
	projects := project.NewSQLRegistry(store)
	p, err := projecttest.CreateWithRoot(ctx, projects, t.TempDir())
	testutil.FailErr(t, "create project", err)
	repos := sessionstore.NewSQL(store)
	sess, err := repos.Sessions.CreateWithStatus(ctx, wire.CreateSessionRequest{ProjectID: p.ID}, p.ID, wire.SessionStatusIdle)
	testutil.FailErr(t, "create session", err)
	return sess
}

func TestPythonReceiptA18ReadsChangesReopenAndCascade(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "store.db")
	store := testdbfixture.OpenPath(t, dbPath)
	sess := seedTestSession(t, store)
	receipts := pythonevidence.NewSQLReceiptStore(store)

	execID := uuid.NewString()
	startedAt := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	completedAt := startedAt.Add(3 * time.Second)

	var reads []pythondocuments.DocumentReadRecord
	// 20 workspace files read (with file-01 reread in chunks at the same revision).
	for i := 1; i <= 20; i++ {
		name := fmt.Sprintf("src/file-%02d.txt", i)
		rev := pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: fmt.Sprintf("hash-%02d", i)}
		reads = append(reads, pythondocuments.DocumentReadRecord{
			ExecutionID:           execID,
			OperationID:           fmt.Sprintf("read-%02d", i),
			Target:                pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: name},
			Revision:              rev,
			BytesDeliveredToGuest: 100,
			UnsavedDraft:          i == 1,
		})
	}
	// Reread file-01 in chunks at the same revision -> must collapse into 1 entry.
	reads = append(reads, pythondocuments.DocumentReadRecord{
		ExecutionID:           execID,
		OperationID:           "read-01-chunk-2",
		Target:                pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "src/file-01.txt"},
		Revision:              pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "hash-01"},
		BytesDeliveredToGuest: 45,
		UnsavedDraft:          true,
	})
	// Open without reading (0 bytes delivered) -> excluded.
	reads = append(reads, pythondocuments.DocumentReadRecord{
		ExecutionID:           execID,
		OperationID:           "open-only",
		Target:                pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "src/opened-not-read.txt"},
		Revision:              pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "hash-open"},
		BytesDeliveredToGuest: 0,
	})
	// Package / runtime / scratch reads -> excluded.
	for _, ns := range []pythonruntime.Namespace{pythonruntime.NamespacePackages, pythonruntime.NamespaceRuntime, pythonruntime.NamespaceScratch} {
		reads = append(reads, pythondocuments.DocumentReadRecord{
			ExecutionID:           execID,
			OperationID:           "non-ws-" + string(ns),
			Target:                pythonruntime.CanonicalTarget{Namespace: ns, RelPath: "mod.py"},
			Revision:              pythondocuments.DocumentRevision{DiskSHA256: "pkg-hash"},
			BytesDeliveredToGuest: 512,
		})
	}

	revOut1 := pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "out-1"}
	revOut2 := pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "out-2"}
	pubs := []pythondocuments.PublicationRecord{
		{
			ExecutionID:       execID,
			OperationID:       "pub-1",
			Operation:         "write",
			Target:            pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "out/a.txt"},
			CommittedRevision: &revOut1,
			BytesWritten:      12,
		},
		{
			ExecutionID:       execID,
			OperationID:       "pub-2",
			Operation:         "create",
			Target:            pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "out/b.txt"},
			CommittedRevision: &revOut2,
			BytesWritten:      24,
		},
	}

	built := pythonevidence.BuildReceipt(pythonevidence.ReceiptInput{
		Execution: pythonevidence.ExecutionRecord{
			ExecutionID:     execID,
			CallID:          "call-a18",
			SessionID:       sess.ID,
			Actor:           "coordinator",
			View:            string(wire.SourceWorkspaceKindProject),
			CleanCompletion: true,
			ExitCode:        0,
			StartedAt:       startedAt,
			CompletedAt:     completedAt,
		},
		Reads:        reads,
		Publications: pubs,
	}, pythonevidence.TestSecretScreener{})

	testutil.FailErr(t, "save python receipt", receipts.SavePythonReceipt(ctx, built))
	before, revBefore, err := receipts.LoadPythonReceipt(ctx, execID)
	testutil.FailErr(t, "load before restart", err)

	if len(before.Reads) != 20 || before.ReadsOmitted != 0 {
		t.Fatalf("reads before restart = %d (omitted %d), want 20 (0)", len(before.Reads), before.ReadsOmitted)
	}
	if before.Reads[0].BytesDelivered != 145 || !before.Reads[0].UnsavedDraft {
		t.Fatalf("collapsed read[0] = %+v, want bytes=145 unsaved_draft=true", before.Reads[0])
	}
	if len(before.Changes) != 2 || before.ChangesOmitted != 0 {
		t.Fatalf("changes before restart = %d, want 2", len(before.Changes))
	}
	if !before.StartedAt.Equal(startedAt) || !before.CompletedAt.Equal(completedAt) {
		t.Fatalf("timestamps = (%v, %v), want (%v, %v)", before.StartedAt, before.CompletedAt, startedAt, completedAt)
	}
	testutil.FailErr(t, "close initial db", store.Close())

	// Reopen DB (simulating restart) and verify identical receipt and revision.
	reopened, reopenedReceipts := openReceiptTestDB(t, dbPath)
	after, revAfter, err := reopenedReceipts.LoadPythonReceipt(ctx, execID)
	testutil.FailErr(t, "load after restart", err)
	if revAfter != revBefore {
		t.Fatalf("revision after restart = %q, want %q", revAfter, revBefore)
	}
	if len(after.Reads) != 20 || len(after.Changes) != 2 {
		t.Fatalf("after restart reads=%d changes=%d, want 20 and 2", len(after.Reads), len(after.Changes))
	}

	// Verify cascade deletion with session.
	repos := sessionstore.NewSQL(reopened)
	testutil.FailErr(t, "delete session", repos.Sessions.Delete(ctx, sess.ID))
	if _, _, err := reopenedReceipts.LoadPythonReceipt(ctx, execID); !errors.Is(err, pythonevidence.ErrReceiptNotFound) {
		t.Fatalf("receipt survived session delete: err = %v", err)
	}
}

func TestPythonReceiptA19PartialMoveRefusalAndHTTP(t *testing.T) {
	execID := uuid.NewString()
	dstRev := pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "dst-rev"}
	srcTarget := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "old.txt"}
	dstTarget := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "new.txt"}

	receipt := pythonevidence.BuildReceipt(pythonevidence.ReceiptInput{
		Execution: pythonevidence.ExecutionRecord{
			ExecutionID:     execID,
			SessionID:       uuid.NewString(),
			Actor:           "coordinator",
			View:            string(wire.SourceWorkspaceKindProject),
			CleanCompletion: false,
			ExitCode:        1,
			StartedAt:       time.Now().UTC().Add(-time.Second),
			CompletedAt:     time.Now().UTC(),
		},
		Publications: []pythondocuments.PublicationRecord{
			// Partial move: destination committed -> change
			{
				ExecutionID:       execID,
				OperationID:       "pub-dst",
				Operation:         "create",
				Target:            dstTarget,
				CommittedRevision: &dstRev,
				BytesWritten:      42,
				PartialFailure:    true,
			},
			// Partial move: failed move attempt without committed revision -> failed_attempt, NEVER a change
			{
				ExecutionID:    execID,
				OperationID:    "pub-move-fail",
				Operation:      "move",
				Target:         dstTarget,
				PreviousTarget: &srcTarget,
				PartialFailure: true,
			},
			// Revision conflict -> conflict, NEVER a change
			{
				ExecutionID: execID,
				OperationID: "pub-conflict",
				Operation:   "write",
				Target:      pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "stale.txt"},
				Conflict: &pythonruntime.RevisionConflict{
					Target:           pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "stale.txt"},
					ExpectedRevision: "v1",
					ActualRevision:   "v2",
				},
			},
		},
		Admissions: []pythonadmission.AdmissionRecord{
			{
				ExecutionID:         execID,
				OperationID:         "adm-allow",
				Family:              pythonruntime.EffectFilesystemRead,
				Operation:           "stat",
				Decision:            pythonruntime.DecisionAllow,
				AuthoritativeTarget: srcTarget,
			},
			{
				ExecutionID:         execID,
				OperationID:         "adm-deny",
				Family:              pythonruntime.EffectFilesystemWrite,
				Operation:           "open",
				Decision:            pythonruntime.DecisionDeny,
				StopCode:            policycode.CommandEffectNotAllowed,
				AuthoritativeTarget: pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: ".git/hooks/pre-commit"},
				Reason:              "protected path with token=ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3",
			},
		},
		HTTPRecords: []pythonadmission.HTTPRecord{
			{
				ExecutionID: execID,
				OperationID: "http-ok",
				Method:      "get",
				URL:         "https://user:pass@api.example.com/v1/items?api_key=secret123",
				Status:      200,
			},
			{
				ExecutionID:    execID,
				OperationID:    "http-partial",
				Method:         "POST",
				URL:            "https://upload.example.com/data",
				Status:         200,
				PartialFailure: true,
				Error:          "stream interrupted with Bearer secret-token-12345678",
			},
			{
				ExecutionID: execID,
				OperationID: "http-unparseable",
				Method:      "GET",
				URL:         "not a valid url with secret=rawsecret999",
				Status:      0,
			},
		},
	}, pythonevidence.TestSecretScreener{})

	if len(receipt.Changes) != 1 || receipt.Changes[0].OperationID != "pub-dst" {
		t.Fatalf("changes = %+v, want only pub-dst", receipt.Changes)
	}
	if len(receipt.FailedAttempts) != 1 || receipt.FailedAttempts[0].OperationID != "pub-move-fail" || !receipt.FailedAttempts[0].PartialFailure {
		t.Fatalf("failed_attempts = %+v, want pub-move-fail with partial_failure=true", receipt.FailedAttempts)
	}
	if len(receipt.Conflicts) != 1 || receipt.Conflicts[0].OperationID != "pub-conflict" {
		t.Fatalf("conflicts = %+v, want pub-conflict", receipt.Conflicts)
	}
	if len(receipt.Refusals) != 1 || receipt.Refusals[0].OperationID != "adm-deny" {
		t.Fatalf("refusals = %+v, want only adm-deny", receipt.Refusals)
	}
	if strings.Contains(receipt.Refusals[0].Reason, "ghp_Kg5FiiXSE4tj3gDONnze6GMypjsxsCu09Aq3") {
		t.Fatalf("refusal reason leaked secret: %q", receipt.Refusals[0].Reason)
	}
	if len(receipt.Network) != 3 {
		t.Fatalf("network = %+v, want 3 entries", receipt.Network)
	}
	if receipt.Network[0].Method != "GET" || receipt.Network[0].Origin != "https://api.example.com" || receipt.Network[0].Status != 200 || receipt.Network[0].PartialFailure {
		t.Fatalf("network[0] = %+v, want GET https://api.example.com 200 partial=false", receipt.Network[0])
	}
	if receipt.Network[1].Method != "POST" || receipt.Network[1].Origin != "https://upload.example.com" || !receipt.Network[1].PartialFailure {
		t.Fatalf("network[1] = %+v, want POST https://upload.example.com partial=true", receipt.Network[1])
	}
	if receipt.Network[2].Origin != "" {
		t.Fatalf("unparseable URL must omit origin, got %q", receipt.Network[2].Origin)
	}
	payload, _, err := pythonevidence.MarshalReceipt(receipt)
	testutil.FailErr(t, "marshal A19 receipt", err)
	if strings.Contains(string(payload), "secret-token-12345678") || strings.Contains(string(payload), "rawsecret999") || strings.Contains(string(payload), "stream interrupted") {
		t.Fatalf("network error prose or secret leaked into payload: %s", string(payload))
	}
}

type literalSecretScreener struct {
	secrets []string
}

func (s literalSecretScreener) ScreenText(text string) (string, int) {
	out := text
	count := 0
	for _, secret := range s.secrets {
		if n := strings.Count(out, secret); n > 0 {
			out = strings.ReplaceAll(out, secret, "[REDACTED]")
			count += n
		}
	}
	return out, count
}

func (literalSecretScreener) ScreenableEnd(_ string, end int) int { return end }

func TestPythonReceiptScreensAllGuestControlledFieldsAndPreservesDistinctReads(t *testing.T) {
	ctx := t.Context()
	store, receipts := openReceiptTestDB(t, filepath.Join(t.TempDir(), "store.db"))
	sess := seedTestSession(t, store)

	const (
		secretAlpha    = "PW_SYNTH_SECRET_ALPHA_987654"
		secretBeta     = "PW_SYNTH_SECRET_BETA_123456"
		secretRedirect = "PW_SYNTH_REDIRECT_TOKEN_444555"
		secretHeader   = "PW_SYNTH_HEADER_TOKEN_666777"
	)
	scr := literalSecretScreener{secrets: []string{secretAlpha, secretBeta, secretRedirect, secretHeader}}

	execID := uuid.NewString()
	latchedAt := time.Date(2026, 12, 3, 10, 0, 1, 0, time.UTC)
	dstRev := pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "rev-" + secretAlpha}
	srcTarget := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "src/from-" + secretAlpha + ".txt", DocumentID: "doc-" + secretAlpha, EntryID: "ent-" + secretBeta}
	dstTarget := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "dst/to-" + secretBeta + ".txt"}

	built := pythonevidence.BuildReceipt(pythonevidence.ReceiptInput{
		Execution: pythonevidence.ExecutionRecord{
			ExecutionID:     execID,
			SessionID:       sess.ID,
			Actor:           "coordinator",
			View:            string(wire.SourceWorkspaceKindProject),
			CleanCompletion: false,
			ExitCode:        1,
			Stop: &pythonruntime.TerminalStop{
				Code:                     policycode.CommandEffectNotAllowed,
				Reason:                   "stopped on " + secretAlpha,
				ControlledHeader:         "Authorization: Bearer " + secretHeader,
				Redirects:                httpevidence.RedirectHops{{Status: 307, URL: "https://example.test/start", Location: "https://example.test/next?token=" + secretRedirect}},
				RedirectSecretReferences: []string{secretRedirect},
				SecretRequestPosition:    "header:" + secretHeader,
				Port:                     8443,
				OperationID:              "op-stop",
				LatchedAt:                latchedAt,
			},
			StartedAt:   time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
			CompletedAt: latchedAt,
		},
		Reads: []pythondocuments.DocumentReadRecord{
			// Two distinct files whose display names coincide after screening!
			{
				ExecutionID:           execID,
				OperationID:           "r-alpha",
				Target:                pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "keys/" + secretAlpha + ".txt"},
				Revision:              pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "same-rev"},
				BytesDeliveredToGuest: 10,
			},
			{
				ExecutionID:           execID,
				OperationID:           "r-beta",
				Target:                pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "keys/" + secretBeta + ".txt"},
				Revision:              pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "same-rev"},
				BytesDeliveredToGuest: 20,
			},
		},
		Publications: []pythondocuments.PublicationRecord{
			{
				ExecutionID:       execID,
				OperationID:       "p-move",
				Operation:         "move",
				Target:            dstTarget,
				PreviousTarget:    &srcTarget,
				CommittedRevision: &dstRev,
				BytesWritten:      5,
			},
			{
				ExecutionID:    execID,
				OperationID:    "p-fail",
				Operation:      "move",
				Target:         dstTarget,
				PreviousTarget: &srcTarget,
				PartialFailure: true,
			},
			{
				ExecutionID: execID,
				OperationID: "p-conflict",
				Operation:   "write",
				Target:      dstTarget,
				Conflict: &pythonruntime.RevisionConflict{
					Target:           dstTarget,
					ExpectedRevision: "exp-" + secretAlpha,
					ActualRevision:   "act-" + secretBeta,
				},
			},
		},
		Admissions: []pythonadmission.AdmissionRecord{
			{
				ExecutionID:         execID,
				OperationID:         "adm-refuse",
				Family:              pythonruntime.EffectFilesystemWrite,
				Operation:           "open",
				Decision:            pythonruntime.DecisionDeny,
				StopCode:            policycode.CommandEffectNotAllowed,
				AuthoritativeTarget: srcTarget,
				Reason:              "denied path " + secretBeta,
			},
		},
		HTTPRecords: []pythonadmission.HTTPRecord{
			{
				ExecutionID: execID,
				OperationID: "http-1",
				Method:      "GET",
				URL:         "https://user:" + secretAlpha + "@" + secretBeta + ".example.com/path/" + secretAlpha + "?k=" + secretBeta,
				Status:      200,
			},
		},
	}, scr)

	// Deduplication happened BEFORE screening: both distinct reads must survive.
	if len(built.Reads) != 2 {
		t.Fatalf("len(reads) = %d, want 2 distinct reads preserved after screening", len(built.Reads))
	}

	testutil.FailErr(t, "save screened receipt", receipts.SavePythonReceipt(ctx, built))

	// Check raw SQLite payload_json directly.
	var rawPayload string
	err := store.QueryRowContext(ctx, `SELECT payload_json FROM python_receipts WHERE execution_id = ?`, execID).Scan(&rawPayload)
	testutil.FailErr(t, "select raw payload_json", err)
	forbidden := []string{secretAlpha, secretBeta, secretRedirect, secretHeader, "controlled_header", "redirects", "redirect_secret_references", "secret_request_position"}
	for _, needle := range forbidden {
		if strings.Contains(rawPayload, needle) {
			t.Fatalf("forbidden token %q leaked into raw sqlite payload_json: %s", needle, rawPayload)
		}
	}

	// Check rendered JSONL document lines and preserved stop code + screened reason.
	loaded, _, err := receipts.LoadPythonReceipt(ctx, execID)
	testutil.FailErr(t, "load screened receipt", err)
	if loaded.Stop == nil || loaded.Stop.Code != policycode.CommandEffectNotAllowed || loaded.Stop.Reason != "stopped on [REDACTED]" || loaded.Stop.At == nil || !loaded.Stop.At.Equal(latchedAt) {
		t.Fatalf("loaded.Stop = %+v, want code=%q reason=%q at=%v", loaded.Stop, policycode.CommandEffectNotAllowed, "stopped on [REDACTED]", latchedAt)
	}
	lines, err := pythonevidence.ReceiptDocumentLines(loaded)
	testutil.FailErr(t, "render screened document lines", err)
	joined := strings.Join(lines, "\n")
	for _, needle := range forbidden {
		if strings.Contains(joined, needle) {
			t.Fatalf("forbidden token %q leaked into rendered document lines: %s", needle, joined)
		}
	}
}

func TestPythonReceiptA23BoundedListsAndOmittedCounts(t *testing.T) {
	execID := uuid.NewString()
	const totalFiles = 1025
	reads := make([]pythondocuments.DocumentReadRecord, 0, totalFiles+2)
	for i := range totalFiles {
		reads = append(reads, pythondocuments.DocumentReadRecord{
			ExecutionID:           execID,
			OperationID:           fmt.Sprintf("r-%d", i),
			Target:                pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: fmt.Sprintf("f/%04d.txt", i)},
			Revision:              pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: fmt.Sprintf("h-%d", i)},
			BytesDeliveredToGuest: 10,
		})
	}
	// Duplicate read of an omitted file must not double-count ReadsOmitted.
	reads = append(reads, reads[totalFiles-1])

	receipt := pythonevidence.BuildReceipt(pythonevidence.ReceiptInput{
		Execution: pythonevidence.ExecutionRecord{
			ExecutionID:     execID,
			SessionID:       uuid.NewString(),
			Actor:           "coordinator",
			View:            string(wire.SourceWorkspaceKindProject),
			CleanCompletion: true,
			StartedAt:       time.Now().UTC(),
			CompletedAt:     time.Now().UTC(),
		},
		Reads: reads,
	}, pythonevidence.TestSecretScreener{})

	if len(receipt.Reads) != pythonevidence.MaxReceiptEntries {
		t.Fatalf("len(reads) = %d, want %d", len(receipt.Reads), pythonevidence.MaxReceiptEntries)
	}
	if receipt.ReadsOmitted != 25 {
		t.Fatalf("reads_omitted = %d, want 25", receipt.ReadsOmitted)
	}

	lines, err := pythonevidence.ReceiptDocumentLines(receipt)
	testutil.FailErr(t, "render receipt lines", err)
	if len(lines) != 1+pythonevidence.MaxReceiptEntries {
		t.Fatalf("line count = %d, want %d", len(lines), 1+pythonevidence.MaxReceiptEntries)
	}
	var prog struct {
		Type   string                               `json:"type"`
		Counts pythonevidence.ReceiptDocumentCounts `json:"counts"`
	}
	testutil.FailErr(t, "unmarshal program row", json.Unmarshal([]byte(lines[0]), &prog))
	if prog.Type != "program" || prog.Counts.Reads != 1000 || prog.Counts.ReadsOmitted != 25 {
		t.Fatalf("program row = %+v, want type=program reads=1000 reads_omitted=25", prog)
	}
}
