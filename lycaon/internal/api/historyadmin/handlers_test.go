package historyadmin

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/historyretention"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHistoryStorageProjectScopeAndPolicyReview(t *testing.T) {
	root := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(root, "store.db"))
	projA := "11111111-1111-4111-8111-111111111111"
	projB := "22222222-2222-4222-8222-222222222222"
	testdbseed.InsertSession(t, database, "sess-a", projA)
	testdbseed.InsertSession(t, database, "sess-b", projB)
	for _, row := range []struct{ id, projectID, sessionID string }{
		{"rcpt-a", projA, "sess-a"},
		{"rcpt-b", projB, "sess-b"},
	} {
		_, err := database.ExecContext(t.Context(), `INSERT INTO llm_calls(id,project_id,session_id,status,started_at,completed_at,prompt_tokens,estimated_nano_usd) VALUES(?,?,?,'reported',?,?,7,100)`,
			row.id, row.projectID, row.sessionID, "2020-01-01T00:00:00Z", "2020-01-01T00:00:00Z")
		testutil.FailErr(t, "seed receipt "+row.id, err)
	}

	svc := historyretention.New(database, filepath.Join(root, "store.db"), nil)
	svc.Now = func() time.Time { return time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC) }
	h := New(svc, &httpio.Responder{Logger: slog.Default()})

	policy := historyretention.DefaultPolicy()
	policy.ReceiptDetail = wire.HistoryRetentionRule{Mode: "max_age", MaxAgeDays: 30}
	jsonReq := func(method, target string, body []byte) *http.Request {
		req := httptest.NewRequest(method, target, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		return req
	}

	// Body with unknown project_id field is refused.
	badBody, err := json.Marshal(map[string]any{"policy": policy, "project_id": projA})
	testutil.FailErr(t, "marshal bad body", err)
	badRec := httptest.NewRecorder()
	h.Preview(badRec, jsonReq(http.MethodPost, "/v1/history-storage/preview", badBody))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("POST preview with project_id in body: status=%d want 400 body=%s", badRec.Code, badRec.Body.String())
	}

	// Preview with project_id in query string returns only project A.
	reqBody, err := json.Marshal(wire.HistoryRetentionRequest{Policy: policy})
	testutil.FailErr(t, "marshal preview request", err)
	prevRec := httptest.NewRecorder()
	h.Preview(prevRec, jsonReq(http.MethodPost, "/v1/history-storage/preview?project_id="+projA, reqBody))
	if prevRec.Code != http.StatusOK {
		t.Fatalf("POST preview?project_id=A: status=%d body=%s", prevRec.Code, prevRec.Body.String())
	}
	var previewA wire.HistoryRetentionPreview
	testutil.FailErr(t, "decode previewA", json.Unmarshal(prevRec.Body.Bytes(), &previewA))
	if previewA.EligibleCount != 1 || len(previewA.Candidates) != 1 || previewA.Candidates[0].ProjectID != projA {
		t.Fatalf("previewA = %+v, want only project A", previewA)
	}

	// PATCH policy with project A's preview must be refused even if project_id is passed in query,
	// and the policy file must stay unchanged.
	policyFile := filepath.Join(root, historyretention.PolicyFilename)
	beforeBytes, beforeErr := os.ReadFile(policyFile)
	patchBody, err := json.Marshal(wire.HistoryRetentionRequest{Policy: policy, PreviewToken: previewA.Token})
	testutil.FailErr(t, "marshal patch body", err)
	patchRec := httptest.NewRecorder()
	h.UpdateStorage(patchRec, jsonReq(http.MethodPatch, "/v1/history-storage?project_id="+projA, patchBody))
	if patchRec.Code != http.StatusConflict {
		t.Fatalf("PATCH with single-project preview: status=%d want 409 body=%s", patchRec.Code, patchRec.Body.String())
	}
	afterBytes, afterErr := os.ReadFile(policyFile)
	if (beforeErr == nil) != (afterErr == nil) || !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("policy file changed after refused PATCH: beforeErr=%v afterErr=%v", beforeErr, afterErr)
	}

	// Prune with project_id in query string removes only project A; project B remains.
	pruneRec := httptest.NewRecorder()
	h.Prune(pruneRec, jsonReq(http.MethodPost, "/v1/history-storage/prune?project_id="+projA, patchBody))
	if pruneRec.Code != http.StatusOK {
		t.Fatalf("POST prune?project_id=A: status=%d body=%s", pruneRec.Code, pruneRec.Body.String())
	}
	var countA, countB int
	testutil.FailErr(t, "count A", database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM llm_calls WHERE project_id=?`, projA).Scan(&countA))
	testutil.FailErr(t, "count B", database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM llm_calls WHERE project_id=?`, projB).Scan(&countB))
	if countA != 0 || countB != 1 {
		t.Fatalf("after pruning project A: countA=%d countB=%d, want 0 and 1", countA, countB)
	}

	// A full-scope preview authorizes saving the policy.
	fullPrevRec := httptest.NewRecorder()
	h.Preview(fullPrevRec, jsonReq(http.MethodPost, "/v1/history-storage/preview", reqBody))
	if fullPrevRec.Code != http.StatusOK {
		t.Fatalf("POST full preview: status=%d body=%s", fullPrevRec.Code, fullPrevRec.Body.String())
	}
	var fullPreview wire.HistoryRetentionPreview
	testutil.FailErr(t, "decode full preview", json.Unmarshal(fullPrevRec.Body.Bytes(), &fullPreview))
	fullPatchBody, err := json.Marshal(wire.HistoryRetentionRequest{Policy: policy, PreviewToken: fullPreview.Token})
	testutil.FailErr(t, "marshal full patch", err)
	fullPatchRec := httptest.NewRecorder()
	h.UpdateStorage(fullPatchRec, jsonReq(http.MethodPatch, "/v1/history-storage", fullPatchBody))
	if fullPatchRec.Code != http.StatusOK {
		t.Fatalf("PATCH with full preview: status=%d body=%s", fullPatchRec.Code, fullPatchRec.Body.String())
	}
}
