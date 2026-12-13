package sourcecontracts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// These looks refer to ledger-only files. A live disk inventory would reconcile them as deletions.
func recordSeenSource(t *testing.T, ledger *sourceledger.Store, ledgerDB *db.Store, p wire.Project, path string) wire.SourcePresentationCompletion {
	t.Helper()
	rootID := p.Roots[0].ID
	testutil.FailErr(t, "record "+path, ledger.Record(t.Context(), sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: rootID, Path: path},
		ProjectID:      p.ID,
		Op:             wire.SourceChangeOpCreate, Origin: wire.SourceChangeOriginExternal, After: []byte(path)}))
	var look wire.SourcePresentationCompletion
	testutil.FailErr(t, "read create effect for "+path, ledgerDB.QueryRowContext(t.Context(), `
		SELECT id, file_id, ordinal FROM source_effects
		WHERE project_id = ? AND root_id = ? AND path = ? AND op = 'create'
	`, p.ID, rootID, path).Scan(&look.EffectID, &look.FileID, &look.Ordinal))
	return look
}

func TestProjectSourceSeenListsALookAndMarkUnseenWithdrawsIt(t *testing.T) {
	ledger, ledgerDB, withLedger := contractfixture.TestSourceLedger(t)
	srv := contractfixture.NewTestServer(t, withLedger, contractfixture.WithPassiveSourceInventory)
	p := contractfixture.CreateProjectForTest(t, srv, t.TempDir())
	look := recordSeenSource(t, ledger, ledgerDB, p, "a.go")
	fileID, ordinal := look.FileID, look.Ordinal

	serve := func(method, target string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, contractfixture.NewAuthedRequest(method, target, bytes.NewReader(body)))
		return w
	}
	base := "/v1/projects/" + p.ID + "/source"

	body, err := json.Marshal(look)
	testutil.FailErr(t, "encode presentation", err)
	if w := serve(http.MethodPost, base+"/seen", body); w.Code != http.StatusNoContent {
		t.Fatalf("complete outside change: status = %d body = %s", w.Code, w.Body.String())
	}

	w := serve(http.MethodGet, base+"/seen", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("seen: status = %d body = %s", w.Code, w.Body.String())
	}
	var list wire.SourceSeenList
	testutil.FailErr(t, "decode seen", json.Unmarshal(w.Body.Bytes(), &list))
	if len(list.Files) != 1 || list.NextCursor != "" || list.Files[0].FileID != fileID ||
		list.Files[0].ThroughOrdinal != ordinal || len(list.Files[0].Effects) != 1 {
		t.Fatalf("seen = %+v, want a.go through %d with its one change", list, ordinal)
	}

	withdraw := func(query string) int {
		t.Helper()
		return serve(http.MethodDelete, base+"/seen/"+fileID+query, nil).Code
	}
	for _, tc := range []struct {
		name, query string
		want        int
	}{
		{"missing look", "", http.StatusBadRequest},
		{"a look that was replaced", fmt.Sprintf("?through_ordinal=%d", ordinal+100), http.StatusConflict},
		{"the listed look", fmt.Sprintf("?through_ordinal=%d", ordinal), http.StatusNoContent},
		{"nothing left to withdraw", fmt.Sprintf("?through_ordinal=%d", ordinal), http.StatusNotFound},
	} {
		if got := withdraw(tc.query); got != tc.want {
			t.Fatalf("%s: status = %d, want %d", tc.name, got, tc.want)
		}
	}

	w = serve(http.MethodGet, base+"/seen", nil)
	testutil.FailErr(t, "decode seen after withdraw", json.Unmarshal(w.Body.Bytes(), &list))
	if len(list.Files) != 0 {
		t.Fatalf("seen after withdraw = %+v, want none", list.Files)
	}
	if w := serve(http.MethodGet, base+"/seen?limit=101", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("oversized limit: status = %d, want 400", w.Code)
	}
}

func TestProjectSourceSeenPagesEveryLookOnce(t *testing.T) {
	ledger, ledgerDB, withLedger := contractfixture.TestSourceLedger(t)
	srv := contractfixture.NewTestServer(t, withLedger, contractfixture.WithPassiveSourceInventory)
	p := contractfixture.CreateProjectForTest(t, srv, t.TempDir())
	base := "/v1/projects/" + p.ID + "/source/seen"
	serve := func(method, target string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, contractfixture.NewAuthedRequest(method, target, bytes.NewReader(body)))
		return w
	}

	want := make(map[string]wire.SourcePresentationCompletion)
	for _, path := range []string{"a.go", "b.go", "c.go"} {
		look := recordSeenSource(t, ledger, ledgerDB, p, path)
		want[path] = look
		body, err := json.Marshal(look)
		testutil.FailErr(t, "encode look", err)
		if w := serve(http.MethodPost, base, body); w.Code != http.StatusNoContent {
			t.Fatalf("look at %s: status = %d body = %s", path, w.Code, w.Body.String())
		}
	}

	listed := map[string]bool{}
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 3 {
			t.Fatal("seen paging did not terminate")
		}
		target := base + "?limit=1"
		if cursor != "" {
			target += "&cursor=" + url.QueryEscape(cursor)
		}
		w := serve(http.MethodGet, target, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("seen page: status = %d body = %s", w.Code, w.Body.String())
		}
		var page wire.SourceSeenList
		testutil.FailErr(t, "decode seen page", json.Unmarshal(w.Body.Bytes(), &page))
		if len(page.Files) != 1 {
			t.Fatalf("page %d has %d looks, want one", pages, len(page.Files))
		}
		for _, file := range page.Files {
			look, ok := want[file.Path]
			if !ok || file.FileID != look.FileID || file.ThroughOrdinal != look.Ordinal ||
				len(file.Effects) != 1 || file.Effects[0].ID != look.EffectID {
				t.Fatalf("unexpected look for %q: %+v, want %+v", file.Path, file, look)
			}
			if listed[file.FileID] {
				t.Fatalf("file %s listed twice", file.FileID)
			}
			listed[file.FileID] = true
		}
		if page.NextCursor == "" {
			break
		}
		if cursor == "" {
			// A cursor continues only the listing that issued it.
			other := serve(http.MethodGet, base+"?mark_user_edits=false&cursor="+url.QueryEscape(page.NextCursor), nil)
			if other.Code != http.StatusBadRequest {
				t.Fatalf("cursor on another listing: status = %d body = %s", other.Code, other.Body.String())
			}
		}
		cursor = page.NextCursor
	}
	if len(listed) != len(want) {
		t.Fatalf("paged %d seen files, want %d", len(listed), len(want))
	}
	if w := serve(http.MethodGet, base+"?cursor="+url.QueryEscape("file-1"), nil); w.Code != http.StatusBadRequest {
		t.Fatalf("plaintext cursor: status = %d, want 400", w.Code)
	}
}
