package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A destructive statement waits for the chat owner's decision on that exact
// proposal. One authorization admits one matching retry; a decline admits
// none; a forged, foreign or malformed review changes nothing.
func TestDatabaseWriteReviewRoute(t *testing.T) {
	e, root, exec := databaseFixture(t)
	list := func() wire.SessionDatabase {
		t.Helper()
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(http.MethodGet, "/v1/sessions/"+e.sessionID+"/databases", nil))
		var out wire.SessionDatabases
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("list status=%d body=%s", w.Code, w.Body.String())
		}
		testutil.FailErr(t, "decode list", json.Unmarshal(w.Body.Bytes(), &out))
		if len(out.Entries) != 1 || out.Entries[0].RootID != root || out.Entries[0].ReadOnly || out.Entries[0].Bytes == 0 {
			t.Fatalf("entries = %+v", out.Entries)
		}
		return out.Entries[0]
	}
	review := func(sid string, body string) (int, wire.DatabaseReviewResult) {
		t.Helper()
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(http.MethodPost, "/v1/sessions/"+sid+"/databases/review", strings.NewReader(body)))
		var out wire.DatabaseReviewResult
		if w.Code == http.StatusOK {
			testutil.FailErr(t, "decode review", json.Unmarshal(w.Body.Bytes(), &out))
		}
		return w.Code, out
	}
	decide := func(plan wire.DatabasePlan, action string) string {
		t.Helper()
		body, err := json.Marshal(wire.DatabaseReviewRequest{RootID: root, ProposalID: plan.ProposalID, Digest: plan.Digest, Action: action})
		testutil.FailErr(t, "encode review", err)
		return string(body)
	}
	pending := func() wire.DatabasePlan {
		t.Helper()
		if _, err := exec(e.sessionID, "DELETE FROM tasks", true); err == nil {
			t.Fatal("destructive statement ran without review")
		}
		plans := list().Plans
		if len(plans) != 1 {
			t.Fatalf("plans = %+v, want one pending write", plans)
		}
		p := plans[0]
		if p.Operation != string(workspace.OperationSQL) || p.State != string(workspace.ReviewAwaitingApproval) || len(p.Impacts) != 1 || p.Impacts[0].Table != "tasks" || p.Impacts[0].ExistingRows != 1 {
			t.Fatalf("pending plan = %+v", p)
		}
		return p
	}

	if plans := list().Plans; len(plans) != 0 {
		t.Fatalf("plans before any write = %+v", plans)
	}
	declined := pending()
	forged := declined
	forged.Digest = strings.Repeat("0", 64)
	for _, c := range []struct {
		sid, body string
		status    int
	}{
		{e.sessionID, `{"action":`, http.StatusBadRequest},
		{e.sessionID, decide(declined, "approve"), http.StatusBadRequest},
		{e.sessionID, decide(forged, "authorize"), http.StatusNotFound},
		{e.childID, decide(declined, "authorize"), http.StatusNotFound},
	} {
		if status, _ := review(c.sid, c.body); status != c.status {
			t.Errorf("review %s from %s = %d, want %d", c.body, c.sid, status, c.status)
		}
	}
	offered := 0
	for _, action := range workspace.AllReviewActionValues() {
		if slices.Contains(declined.AllowedActions, string(action)) {
			offered++
			continue
		}
		if status, _ := review(e.sessionID, decide(declined, string(action))); status == http.StatusOK {
			t.Errorf("accepted %s, offered %v", action, declined.AllowedActions)
		}
	}
	if offered != 2 {
		t.Fatalf("a waiting write offers %v", declined.AllowedActions)
	}
	if status, out := review(e.sessionID, decide(declined, "decline")); status != http.StatusOK || out.Plan.State != string(workspace.ReviewDeclined) || out.Plan.ProposalID != declined.ProposalID {
		t.Fatalf("decline = %d %+v", status, out.Plan)
	}
	if plans := list().Plans; len(plans) != 0 {
		t.Fatalf("declined write still pending: %+v", plans)
	}
	if status, _ := review(e.sessionID, decide(declined, "authorize")); status != http.StatusNotFound {
		t.Fatalf("authorized a declined proposal: %d", status)
	}
	authorized := pending()
	if status, out := review(e.sessionID, decide(authorized, "authorize")); status != http.StatusOK || out.Plan.State != string(workspace.ReviewAuthorized) || len(out.Plan.Impacts) != 1 {
		t.Fatalf("authorize = %d %+v", status, out.Plan)
	}
	if _, err := exec(e.sessionID, "DELETE FROM tasks", true); err != nil {
		t.Fatalf("authorized retry refused: %v", err)
	}
	if out, err := exec(e.sessionID, "SELECT count(*) FROM tasks", false); err != nil || out != "0\n" {
		t.Fatalf("rows after authorized delete = %q, %v", out, err)
	}
	if _, err := exec(e.sessionID, "INSERT INTO tasks VALUES(1)", false); err != nil {
		t.Fatalf("reseed: %v", err)
	}
	if _, err := exec(e.sessionID, "DELETE FROM tasks", true); err == nil {
		t.Fatal("one authorization admitted a second write")
	}
}

// The archive route refuses a malformed or unbound transfer before it reads
// the database, and never accepts a file with an export.
func TestArchiveRouteRefusesUnboundTransfers(t *testing.T) {
	e, root, _ := investigationFixture(t)
	valid := wire.DatabaseArchiveRequest{RootID: root, Action: "export", Mode: "inspect", Generation: 1, Table: "tasks", OperationID: "4f1c1c2e-8b55-4b8e-9f37-1b6c7f2a9d10"}
	send := func(body []byte) int {
		t.Helper()
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(http.MethodPost, "/v1/sessions/"+e.sessionID+"/archives", bytes.NewReader(body)))
		if w.Code != http.StatusOK && bytes.Contains(w.Body.Bytes(), []byte(`"image"`)) {
			t.Fatalf("refusal carried content: %s", w.Body.String())
		}
		return w.Code
	}
	encode := func(edit func(*wire.DatabaseArchiveRequest)) []byte {
		r := valid
		edit(&r)
		b, err := json.Marshal(r)
		testutil.FailErr(t, "encode", err)
		return b
	}
	for name, body := range map[string][]byte{
		"malformed":   []byte(`{"root_id":`),
		"operation":   encode(func(r *wire.DatabaseArchiveRequest) { r.OperationID = "not-a-uuid" }),
		"table":       encode(func(r *wire.DatabaseArchiveRequest) { r.Table = strings.Repeat("t", 257) }),
		"encoding":    encode(func(r *wire.DatabaseArchiveRequest) { r.Action, r.Image = "import", "!!!!" }),
		"root":        encode(func(r *wire.DatabaseArchiveRequest) { r.RootID = "unknown" }),
		"export file": encode(func(r *wire.DatabaseArchiveRequest) { r.Mode, r.Image = "apply", "AAAA" }),
	} {
		if status := send(body); status != http.StatusBadRequest {
			t.Errorf("%s transfer = %d, want refusal", name, status)
		}
	}
	if status := send(encode(func(*wire.DatabaseArchiveRequest) {})); status != http.StatusOK {
		t.Fatalf("valid export preview = %d", status)
	}
}

// Investigation offers exist only for one named root with worker tasks; an
// ambiguous query or malformed transfer is refused before any review.
func TestInvestigationRouteRequiresOneRoot(t *testing.T) {
	e, root, _ := investigationFixture(t)
	send := func(method, target, body string) (int, string) {
		t.Helper()
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(method, "/v1/sessions/"+e.sessionID+"/investigations"+target, strings.NewReader(body)))
		return w.Code, w.Body.String()
	}
	status, body := send(http.MethodGet, "?root_id="+root, "")
	var none wire.InvestigationOptions
	if status != http.StatusOK || json.Unmarshal([]byte(body), &none) != nil || none.Offers == nil || len(none.Offers) != 0 || none.NextCursor != "" {
		t.Fatalf("no workers = %d %s", status, body)
	}
	for _, c := range []struct{ method, target, body string }{
		{http.MethodGet, "", ""},
		{http.MethodGet, "?root_id=" + root + "&root_id=" + root, ""},
		{http.MethodPost, "", `{"action":`},
	} {
		if status, body := send(c.method, c.target, c.body); status != http.StatusBadRequest || strings.Contains(body, "offers") {
			t.Errorf("%s %q = %d %s, want refusal", c.method, c.target, status, body)
		}
	}
}
