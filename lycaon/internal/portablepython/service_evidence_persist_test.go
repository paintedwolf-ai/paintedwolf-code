package portablepython

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

type failingReceiptSink struct {
	execCalls       int
	failStart       bool
	failCompletion  bool
	failAdmission   bool
	failHTTP        bool
	failPublication bool
}

func (s *failingReceiptSink) PersistExecution(_ context.Context, _ pythonevidence.ExecutionRecord) error {
	s.execCalls++
	if s.failStart && s.execCalls == 1 {
		return errors.New("start sink error secret=TOPSECRET")
	}
	if s.failCompletion && s.execCalls >= 2 {
		return errors.New("completion sink error secret=TOPSECRET")
	}
	return nil
}

func (s *failingReceiptSink) PersistAdmission(_ context.Context, _ pythonevidence.LedgerAdmission) error {
	if s.failAdmission {
		return errors.New("admission sink error secret=TOPSECRET")
	}
	return nil
}

func (s *failingReceiptSink) PersistHTTP(_ context.Context, _ pythonevidence.LedgerHTTP) error {
	if s.failHTTP {
		return errors.New("http sink error secret=TOPSECRET")
	}
	return nil
}

func (s *failingReceiptSink) PersistPublication(_ context.Context, _ pythonevidence.LedgerPublication) error {
	if s.failPublication {
		return errors.New("publication sink error secret=TOPSECRET")
	}
	return nil
}

type redactingScreener struct{}

func (redactingScreener) ScreenText(text string) (string, int) {
	if strings.Contains(text, "TOPSECRET") {
		return strings.ReplaceAll(text, "TOPSECRET", "[REDACTED]"), 1
	}
	return text, 0
}

func (redactingScreener) ScreenableEnd(_ string, end int) int { return end }

type capturedWarnRecord struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type capturingLogHandler struct {
	mu      sync.Mutex
	records []capturedWarnRecord
}

func (h *capturingLogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn
}

func (h *capturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]string)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedWarnRecord{level: r.Level, msg: r.Message, attrs: attrs})
	h.mu.Unlock()
	return nil
}

func (h *capturingLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *capturingLogHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *capturingLogHandler) snapshot() []capturedWarnRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedWarnRecord, len(h.records))
	copy(out, h.records)
	return out
}

func TestFinalizeResponseKeepsRunResultAndLogsWarningOnEachFailedSaveAndNormalReopen(t *testing.T) {
	cases := []struct {
		name         string
		sink         *failingReceiptSink
		receiptStore pythonevidence.ReceiptStore
		wantStep     string
		wantText     string
	}{
		{
			name:     "execution start save failure",
			sink:     &failingReceiptSink{failStart: true},
			wantStep: "execution_start",
			wantText: "start sink error secret=[REDACTED]",
		},
		{
			name:     "finished run save failure",
			sink:     &failingReceiptSink{failCompletion: true},
			wantStep: "completion",
			wantText: "completion sink error secret=[REDACTED]",
		},
		{
			name:     "admission save failure",
			sink:     &failingReceiptSink{failAdmission: true},
			wantStep: "admission",
			wantText: "admission sink error secret=[REDACTED]",
		},
		{
			name:     "http save failure",
			sink:     &failingReceiptSink{failHTTP: true},
			wantStep: "http",
			wantText: "http sink error secret=[REDACTED]",
		},
		{
			name:     "publication save failure",
			sink:     &failingReceiptSink{failPublication: true},
			wantStep: "publication",
			wantText: "publication sink error secret=[REDACTED]",
		},
		{
			name:         "receipt save failure",
			sink:         &failingReceiptSink{},
			receiptStore: &captureReceiptStore{saveErr: errors.New("receipt store error secret=TOPSECRET")},
			wantStep:     "receipt",
			wantText:     "receipt store error secret=[REDACTED]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := &capturingLogHandler{}
			prev := slog.Default()
			slog.SetDefault(slog.New(handler))
			t.Cleanup(func() { slog.SetDefault(prev) })

			svc := &Service{
				receiptSink:     tc.sink,
				receiptStore:    tc.receiptStore,
				screener:        redactingScreener{},
				clock:           pythonruntime.NewSystemClock(),
				runtimeManifest: &pythonruntime.ImageManifest{ImageID: "img-test"},
			}
			memAdm := pythonadmission.NewMemoryEvidenceStore()
			memAdm.RecordAdmission(pythonadmission.AdmissionRecord{
				ExecutionID: "exec-1",
				OperationID: "op-adm-1",
			})
			memAdm.RecordHTTP(pythonadmission.HTTPRecord{
				ExecutionID: "exec-1",
				OperationID: "op-http-1",
				Method:      "GET",
				URL:         "https://example.invalid/data",
			})
			memDoc := pythondocuments.NewEvidenceLog()
			memDoc.RecordPublication(pythondocuments.PublicationRecord{
				ExecutionID: "exec-1",
				OperationID: "op-pub-1",
				Target:      pythonruntime.CanonicalTarget{RelPath: "out.txt"},
			})
			resp := &ToolResponse{
				ExecutionID:     "exec-1",
				CleanCompletion: true,
				ExitCode:        0,
				Stdout:          "ok\n",
			}
			svc.finalizeResponse(t.Context(), ToolRequest{
				Caller: Caller{
					SessionID: "sess-1",
					CallID:    "call-1",
					Actor:     "agent",
					View:      "workspace",
				},
				Code: "print('ok')",
			}, resp, time.Now().UTC(), memAdm, memDoc)

			if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Stdout != "ok\n" {
				t.Fatalf("run result altered on save failure: %+v", resp)
			}
			records := handler.snapshot()
			if len(records) != 1 {
				t.Fatalf("warning log count = %d, want 1 (%+v)", len(records), records)
			}
			rec := records[0]
			if rec.level != slog.LevelWarn {
				t.Fatalf("log level = %v, want WARN", rec.level)
			}
			if rec.attrs["execution_id"] != "exec-1" {
				t.Fatalf("execution_id attr = %q, want %q", rec.attrs["execution_id"], "exec-1")
			}
			if rec.attrs["step"] != tc.wantStep {
				t.Fatalf("step attr = %q, want %q", rec.attrs["step"], tc.wantStep)
			}
			if !strings.Contains(rec.attrs["error"], tc.wantText) || strings.Contains(rec.attrs["error"], "TOPSECRET") {
				t.Fatalf("error attr = %q, want screened substring %q without raw secret", rec.attrs["error"], tc.wantText)
			}
		})
	}

	t.Run("normal reopen preserves completed run admission and publication", assertNormalReopenPreservesCompletedRun)
}

func assertNormalReopenPreservesCompletedRun(t *testing.T) {
	t.Helper()
	handler := &capturingLogHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(prev) })

	dir := t.TempDir()
	store, err := NewFileReceiptStore(dir)
	if err != nil {
		t.Fatalf("NewFileReceiptStore: %v", err)
	}
	svc := &Service{
		receiptSink:     store,
		screener:        pythonevidence.TestSecretScreener{},
		clock:           pythonruntime.NewSystemClock(),
		runtimeManifest: &pythonruntime.ImageManifest{ImageID: "img-test"},
	}
	memAdm := pythonadmission.NewMemoryEvidenceStore()
	memAdm.RecordAdmission(pythonadmission.AdmissionRecord{
		ExecutionID: "exec-reopen",
		OperationID: "op-adm-1",
	})
	memDoc := pythondocuments.NewEvidenceLog()
	memDoc.RecordPublication(pythondocuments.PublicationRecord{
		ExecutionID: "exec-reopen",
		OperationID: "op-pub-1",
		Target:      pythonruntime.CanonicalTarget{RelPath: "out.txt"},
	})
	resp := &ToolResponse{
		ExecutionID:     "exec-reopen",
		CleanCompletion: true,
		ExitCode:        0,
		Stdout:          "hello\n",
	}
	svc.finalizeResponse(t.Context(), ToolRequest{
		Caller: Caller{
			SessionID: "sess-reopen",
			CallID:    "call-reopen",
			Actor:     "agent",
			View:      "workspace",
		},
		Code: "print('hello')",
	}, resp, time.Now().UTC(), memAdm, memDoc)

	if len(handler.snapshot()) != 0 {
		t.Fatalf("unexpected warnings on healthy save: %+v", handler.snapshot())
	}
	reopened, err := NewFileReceiptStore(dir)
	if err != nil {
		t.Fatalf("reopen NewFileReceiptStore: %v", err)
	}
	scope := pythonevidence.ViewerScope{
		Role:      pythonevidence.RoleCoordinator,
		SessionID: "sess-reopen",
		Actor:     "agent",
		View:      "workspace",
	}
	proj, err := reopened.ProjectPersistedForDen("exec-reopen", scope)
	if err != nil {
		t.Fatalf("ProjectPersistedForDen after reopen: %v", err)
	}
	if !proj.CleanCompletion || proj.ExitCode != 0 {
		t.Fatalf("reopened projection did not preserve clean completion: %+v", proj)
	}
	adms, err := reopened.LoadAdmissionsForScope("exec-reopen", scope)
	if err != nil || len(adms) != 1 {
		t.Fatalf("reopened admissions = (%d, %v), want (1, nil)", len(adms), err)
	}
	pubs, err := reopened.LoadPublications("exec-reopen")
	if err != nil || len(pubs) != 1 {
		t.Fatalf("reopened publications = (%d, %v), want (1, nil)", len(pubs), err)
	}
}

type failingRetainedArtifactSink struct {
	failingReceiptSink
	failRetained bool
}

func (s *failingRetainedArtifactSink) PersistRetainedArtifact(_ context.Context, _ pythonevidence.RetainedArtifactSummary) error {
	if s.failRetained {
		return errors.New("retained artifact sink error secret=TOPSECRET")
	}
	return nil
}

func TestFinalizeResponsePersistsRetainedStderrAcrossRestartAndLogsRetainedErrors(t *testing.T) {
	t.Run("long stderr is readable after store reopen", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewFileReceiptStore(dir)
		if err != nil {
			t.Fatalf("NewFileReceiptStore: %v", err)
		}
		blobs := blobstore.Store{Root: t.TempDir(), Dir: "python-output"}
		port := NewBlobRetainedStreamPort(blobs)
		clk := pythonruntime.NewSystemClock()
		scr := pythonevidence.TestSecretScreener{}
		retained := pythonevidence.NewTestRetainedArtifactStore(pythonevidence.RetainedArtifactConfig{
			Screener:     scr,
			Now:          clk.Now,
			StreamPort:   port,
			MaxArtifacts: 2,
		})
		svc := &Service{
			receiptSink:     store,
			retainedStore:   retained,
			streamPort:      port,
			screener:        scr,
			clock:           clk,
			inlineBudget:    16,
			runtimeManifest: &pythonruntime.ImageManifest{ImageID: "img-test"},
		}
		longStdout := strings.Repeat("out-line-", 10)
		longStderr := strings.Repeat("err-line-", 10)
		resp := &ToolResponse{
			ExecutionID:     "exec-long-err",
			CleanCompletion: true,
			ExitCode:        1,
			Stdout:          longStdout,
			Stderr:          longStderr,
		}
		req := ToolRequest{
			Caller: Caller{
				SessionID: "sess-long-err",
				CallID:    "call-long-err",
				Actor:     "agent",
				View:      "workspace",
			},
			Code: "import sys; sys.stderr.write('x'*90)",
		}
		earlier := &ToolResponse{ExecutionID: "earlier", Stdout: "earlier-" + longStdout, Stderr: "earlier-" + longStderr}
		svc.finalizeResponse(t.Context(), req, earlier, time.Now().UTC(), nil, nil)
		svc.finalizeResponse(t.Context(), req, resp, time.Now().UTC(), nil, nil)

		if resp.RetainedStdoutArtifactID == "" || resp.RetainedStderrArtifactID == "" {
			t.Fatalf("expected both retained artifact IDs, got stdout=%q stderr=%q", resp.RetainedStdoutArtifactID, resp.RetainedStderrArtifactID)
		}

		reopened, err := NewFileReceiptStore(dir)
		if err != nil {
			t.Fatalf("reopen NewFileReceiptStore: %v", err)
		}
		reopenedSvc := &Service{
			receiptSink: reopened,
			streamPort:  NewBlobRetainedStreamPort(blobs),
		}
		scope := pythonevidence.ViewerScope{
			Role:      pythonevidence.RoleCoordinator,
			SessionID: "sess-long-err",
			Actor:     "agent",
			View:      "workspace",
		}
		worker := scope
		worker.Role = pythonevidence.RoleWorker
		old, err := reopenedSvc.ReadRetainedOutputForSession(t.Context(), worker, earlier.RetainedStdoutArtifactID)
		if err != nil || string(old) != "earlier-"+longStdout {
			t.Fatalf("released stream after restart: %q, %v", old, err)
		}
		for _, role := range []pythonevidence.VisibilityRole{pythonevidence.RoleCoordinator, pythonevidence.RoleReadOnly, pythonevidence.RoleWorker} {
			other := scope
			other.Role = role
			if role == pythonevidence.RoleWorker {
				other.Actor, other.View = "different-worker", "worktree"
			} else {
				other.SessionID = "another-session"
			}
			if data, err := reopenedSvc.ReadRetainedOutputForSession(t.Context(), other, earlier.RetainedStdoutArtifactID); data != nil || !errors.Is(err, pythonevidence.ErrAccessDenied) {
				t.Fatalf("foreign viewer %s received %d bytes, err %v", role, len(data), err)
			}
		}
		incomplete := scope
		incomplete.Actor = ""
		if _, err := reopenedSvc.ReadRetainedOutputForSession(t.Context(), incomplete, earlier.RetainedStdoutArtifactID); !errors.Is(err, pythonevidence.ErrIncompleteScope) {
			t.Fatalf("incomplete viewer: %v", err)
		}
		gotOut, err := reopenedSvc.ReadRetainedOutputForSession(t.Context(), scope, resp.RetainedStdoutArtifactID)
		if err != nil || string(gotOut) != longStdout {
			t.Fatalf("reopened stdout = (%q, %v), want (%q, nil)", gotOut, err, longStdout)
		}
		gotErr, err := reopenedSvc.ReadRetainedOutputForSession(t.Context(), scope, resp.RetainedStderrArtifactID)
		if err != nil || string(gotErr) != longStderr {
			t.Fatalf("reopened stderr = (%q, %v), want (%q, nil)", gotErr, err, longStderr)
		}
	})

	t.Run("retained artifact persist errors are logged with screened text", func(t *testing.T) {
		handler := &capturingLogHandler{}
		prev := slog.Default()
		slog.SetDefault(slog.New(handler))
		t.Cleanup(func() { slog.SetDefault(prev) })

		clk := pythonruntime.NewSystemClock()
		scr := redactingScreener{}
		retained := pythonevidence.NewTestRetainedArtifactStore(pythonevidence.RetainedArtifactConfig{
			Screener: scr,
			Now:      clk.Now,
		})
		svc := &Service{
			receiptSink:     &failingRetainedArtifactSink{failRetained: true},
			retainedStore:   retained,
			screener:        scr,
			clock:           clk,
			inlineBudget:    8,
			runtimeManifest: &pythonruntime.ImageManifest{ImageID: "img-test"},
		}
		resp := &ToolResponse{
			ExecutionID:     "exec-persist-err",
			CleanCompletion: true,
			ExitCode:        1,
			Stdout:          "0123456789abcdef",
			Stderr:          "fedcba9876543210",
		}
		svc.finalizeResponse(t.Context(), ToolRequest{
			Caller: Caller{
				SessionID: "sess-persist-err",
				CallID:    "call-persist-err",
				Actor:     "agent",
				View:      "workspace",
			},
		}, resp, time.Now().UTC(), nil, nil)

		records := handler.snapshot()
		if len(records) != 2 {
			t.Fatalf("warning log count = %d, want 2 (stdout and stderr retained persist errors): %+v", len(records), records)
		}
		for _, rec := range records {
			if strings.Contains(rec.attrs["error"], "TOPSECRET") {
				t.Fatalf("retained error leaked raw secret: %+v", rec)
			}
		}
	})
}
