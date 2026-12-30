package portablepython

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

type failingReceiptSink struct {
	execCalls       int
	failCompletion  bool
	failAdmission   bool
	failPublication bool
}

func (s *failingReceiptSink) PersistExecution(_ context.Context, _ pythonevidence.ExecutionRecord) error {
	s.execCalls++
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
		name     string
		sink     *failingReceiptSink
		wantStep string
		wantText string
	}{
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
			name:     "publication save failure",
			sink:     &failingReceiptSink{failPublication: true},
			wantStep: "publication",
			wantText: "publication sink error secret=[REDACTED]",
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
				screener:        redactingScreener{},
				clock:           pythonruntime.NewSystemClock(),
				runtimeManifest: &pythonruntime.ImageManifest{ImageID: "img-test"},
			}
			memAdm := pythonadmission.NewMemoryEvidenceStore()
			memAdm.RecordAdmission(pythonadmission.AdmissionRecord{
				ExecutionID: "exec-1",
				OperationID: "op-adm-1",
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
			svc.finalizeResponse(t.Context(), settledRun{
				req: ToolRequest{
					SessionID: "sess-1",
					CallID:    "call-1",
					Actor:     "agent",
					View:      "workspace",
					Code:      "print('ok')",
				},
				memAdm: memAdm,
				memDoc: memDoc,
			}, resp, time.Now().UTC())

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
	svc.finalizeResponse(t.Context(), settledRun{
		req: ToolRequest{
			SessionID: "sess-reopen",
			CallID:    "call-reopen",
			Actor:     "agent",
			View:      "workspace",
			Code:      "print('hello')",
		},
		memAdm: memAdm,
		memDoc: memDoc,
	}, resp, time.Now().UTC())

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
