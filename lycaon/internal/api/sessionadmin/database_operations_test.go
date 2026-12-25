package sessionadmin

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestClassifyTransferRefusalDistinguishesImageLimitFromChatQuota(t *testing.T) {
	if reason, ok := classifyTransferRefusal("export", shell.ErrImageTooLarge); !ok || reason != wire.DatabaseTransferReasonTooLarge {
		t.Fatalf("ErrImageTooLarge = (%q, %v), want (%q, true)", reason, ok, wire.DatabaseTransferReasonTooLarge)
	}
	if reason, ok := classifyTransferRefusal("export", shell.ErrQuota); ok {
		t.Fatalf("chat ErrQuota classified as (%q, true), want unclassified so it does not claim 8 MiB table limit", reason)
	}
	if reason, ok := classifyTransferRefusal("export", shell.Classify(shell.BudgetExceeded, errors.New("statement limit"))); ok {
		t.Fatalf("BudgetExceeded classified as (%q, true), want unclassified", reason)
	}
	if reason, ok := classifyTransferRefusal("export", workspace.ErrNothingToTransfer); !ok || reason != wire.DatabaseTransferReasonNothingToTransfer {
		t.Fatalf("ErrNothingToTransfer = (%q, %v), want (%q, true)", reason, ok, wire.DatabaseTransferReasonNothingToTransfer)
	}
	// An Uncertain error joined with a refusal cause must stay unconfirmed,
	// never downgraded to a transfer refusal.
	uncertain := shell.Classify(shell.Uncertain, errors.New("commit unconfirmed"))
	for _, joined := range []error{
		errors.Join(uncertain, workspace.ErrStale),
		errors.Join(uncertain, workspace.ErrNothingToTransfer),
		errors.Join(uncertain, shell.ErrTableExists),
	} {
		if reason, ok := classifyTransferRefusal("import", joined); ok {
			t.Fatalf("Uncertain joined error %v classified as (%q, true), want unclassified", joined, reason)
		}
	}
}

func TestDatabaseCheckMarkerLifecycle(t *testing.T) {
	s := &Lifecycle{responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}}

	// After a check that finds no receipt ("nothing was saved"), a late change
	// for the same operation must still be refused.
	rec := httptest.NewRecorder()
	if !s.beginDatabaseCheck(rec, "sess-1", "op-none") {
		t.Fatalf("beginDatabaseCheck returned false, status=%d", rec.Code)
	}
	recLate := httptest.NewRecorder()
	if _, ok := s.beginDatabaseChange(recLate, "sess-1", "op-none"); ok || recLate.Code != http.StatusConflict {
		t.Fatalf("late beginDatabaseChange after nothing-saved check: ok=%v status=%d want false/409", ok, recLate.Code)
	}

	// When a stored receipt speaks for the operation, clearDatabaseChecked
	// removes the marker.
	recFound := httptest.NewRecorder()
	if !s.beginDatabaseCheck(recFound, "sess-1", "op-found") {
		t.Fatalf("beginDatabaseCheck(op-found) returned false, status=%d", recFound.Code)
	}
	s.clearDatabaseChecked("sess-1", "op-found")
	if _, exists := s.databaseOperations.Load(databaseOperation{session: "sess-1", id: "op-found"}); exists {
		t.Fatal("op-found marker remained after stored receipt cleared it")
	}

	// Closing a chat removes its remaining checked markers without touching
	// other chats.
	recOther := httptest.NewRecorder()
	if !s.beginDatabaseCheck(recOther, "sess-2", "op-other") {
		t.Fatalf("beginDatabaseCheck(sess-2) returned false, status=%d", recOther.Code)
	}
	s.clearSessionDatabaseOperations("sess-1")
	if _, exists := s.databaseOperations.Load(databaseOperation{session: "sess-1", id: "op-none"}); exists {
		t.Fatal("sess-1 marker remained after session closed")
	}
	if _, exists := s.databaseOperations.Load(databaseOperation{session: "sess-2", id: "op-other"}); !exists {
		t.Fatal("sess-2 marker was removed when sess-1 closed")
	}
}
