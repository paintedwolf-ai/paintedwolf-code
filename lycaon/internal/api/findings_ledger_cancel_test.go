package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
)

func TestWriteExportDocumentChecksCancellationBeforeWritingFile(t *testing.T) {
	t.Parallel()
	f := &Findings{responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	req := httptest.NewRequest(http.MethodPost, "/v1/projects/p1/findings/export", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	f.writeExportDocument(w, req, "application/sarif+json", "project-findings.sarif", []byte(`{"version":"2.1.0"}`))

	if w.Code != httpio.StatusClientClosedRequest {
		t.Fatalf("status = %d, want %d", w.Code, httpio.StatusClientClosedRequest)
	}
	if disp := w.Header().Get("Content-Disposition"); disp != "" {
		t.Fatalf("Content-Disposition = %q, want empty", disp)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("wrote %d bytes after cancellation, want 0", w.Body.Len())
	}
}
