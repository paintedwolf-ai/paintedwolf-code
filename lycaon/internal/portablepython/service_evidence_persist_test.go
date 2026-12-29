package portablepython

import (
	"context"
	"errors"
	"strings"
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
		return errors.New("completion sink error")
	}
	return nil
}

func (s *failingReceiptSink) PersistAdmission(_ context.Context, _ pythonevidence.LedgerAdmission) error {
	if s.failAdmission {
		return errors.New("admission sink error")
	}
	return nil
}

func (s *failingReceiptSink) PersistHTTP(_ context.Context, _ pythonevidence.LedgerHTTP) error {
	return nil
}

func (s *failingReceiptSink) PersistPublication(_ context.Context, _ pythonevidence.LedgerPublication) error {
	if s.failPublication {
		return errors.New("publication sink error")
	}
	return nil
}

func TestFinalizeResponseKeepsRunResultAndReportsEachFailedSaveAndNormalReopen(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		sink     *failingReceiptSink
		wantText string
	}{
		{
			name:     "finished run save failure",
			sink:     &failingReceiptSink{failCompletion: true},
			wantText: "completion sink error",
		},
		{
			name:     "admission save failure",
			sink:     &failingReceiptSink{failAdmission: true},
			wantText: "admission sink error",
		},
		{
			name:     "publication save failure",
			sink:     &failingReceiptSink{failPublication: true},
			wantText: "publication sink error",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &Service{
				receiptSink:     tc.sink,
				screener:        pythonevidence.TestSecretScreener{},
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
			svc.finalizeResponse(t.Context(), ToolRequest{
				SessionID: "sess-1",
				CallID:    "call-1",
				Actor:     "agent",
				View:      "workspace",
				Code:      "print('ok')",
			}, resp, time.Now().UTC(), memAdm, memDoc)

			if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Stdout != "ok\n" {
				t.Fatalf("run result altered on save failure: %+v", resp)
			}
			if len(resp.ReceiptPersistErrors) == 0 || !strings.Contains(strings.Join(resp.ReceiptPersistErrors, "; "), tc.wantText) {
				t.Fatalf("ReceiptPersistErrors = %v, want substring %q", resp.ReceiptPersistErrors, tc.wantText)
			}
		})
	}

	t.Run("normal reopen preserves completed run admission and publication", func(t *testing.T) {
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
			SessionID: "sess-reopen",
			CallID:    "call-reopen",
			Actor:     "agent",
			View:      "workspace",
			Code:      "print('hello')",
		}, resp, time.Now().UTC(), memAdm, memDoc)

		if len(resp.ReceiptPersistErrors) != 0 {
			t.Fatalf("unexpected ReceiptPersistErrors on normal save: %v", resp.ReceiptPersistErrors)
		}

		reopened, err := NewFileReceiptStore(dir)
		if err != nil {
			t.Fatalf("reopen FileReceiptStore: %v", err)
		}
		scope := pythonevidence.ViewerScope{
			Role:      pythonevidence.RoleCoordinator,
			SessionID: "sess-reopen",
			Actor:     "agent",
			View:      "workspace",
		}
		proj, err := reopened.ProjectPersistedForDen("exec-reopen", scope)
		if err != nil {
			t.Fatalf("ProjectPersistedForDen: %v", err)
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
	})
}
