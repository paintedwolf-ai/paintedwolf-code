package page

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/browserengine/browsertest"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestPageActionVerifiesOnlyTheDeclaredLiveDocumentTransition(t *testing.T) {
	browsertest.SkipIfNoBrowser(t)
	root := t.TempDir()
	testutil.FailErr(t, "seed game", os.WriteFile(filepath.Join(root, "index.html"), []byte(`<button id="move" onclick="document.querySelector('#result').textContent='Won'">Move</button><p id="result">Playing</p>`), 0600))
	pool := browser.NewPool("")
	pool.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(pool.Close)
	pages := pagesession.NewRegistry(pagesession.DefaultConfig())
	t.Cleanup(func() { pages.Close(t.Context()) })
	held, err := browser.OpenHeld(t.Context(), pool, browser.OpenOpts{ProjectDir: root})
	testutil.FailErr(t, "open", err)
	entry, err := pages.Open(t.Context(), "session", held)
	testutil.FailErr(t, "register", err)
	version := documentVersion(t.Context(), entry)
	if version == "" {
		t.Fatal("missing loaded document identity")
	}
	db := testdbfixture.Open(t, "transition.db")
	testdbseed.InsertWorkflowRun(t, db, "run", "session", testdbseed.DefaultProjectID)
	store := progresstest.Over(db, progress.NewSQLStore(db))
	args := map[string]any{"id": entry.ID, "actions": []any{map[string]any{"type": "click", "selector": "#move"}}}
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "session", ToolCallID: "move"}, Turn: tools.InvocationTurn{UserIntentID: "intent"}}
	for _, document := range []string{"old-document", version} {
		res, err := store.Apply(t.Context(), "session", progresstest.Edit{Add: []progresstest.Item{{Label: "Game outcome", Objective: &progress.ObjectiveSpec{Artifact: progress.VerificationArtifact{Kind: "deployment", Identity: entry.ID, Version: document}, Predicate: progress.VerificationPredicate{Kind: "transition", ActionSelector: "#move", Selector: "#result", Expected: "Won"}}}}}, progresstest.Turn{ID: "intent"})
		testutil.FailErr(t, "declare", err)
		args["objective_id"] = res.AddedItemIDs[0]
		output, err := ActHandler(pages, nil, store)(t.Context(), args, tc)
		if document != version {
			if err == nil {
				t.Fatal("stale document accepted")
			}
			continue
		}
		testutil.FailErr(t, "drive game", err)
		var result pageActResult
		testutil.FailErr(t, "decode drive", json.Unmarshal([]byte(output), &result))
		if result.Verification == nil || result.Verification.Status != "verified" || result.Verification.ReceiptID != "move" {
			t.Fatalf("decision %+v", result.Verification)
		}
	}
	reopened, err := progress.NewSQLStore(db).Snapshot(t.Context(), "session")
	testutil.FailErr(t, "reopen", err)
	if reopened.Rows[0].Verification.Decision.Status != "unverified" || reopened.Rows[1].Verification.Decision.Status != "verified" {
		t.Fatalf("reopened: %+v", reopened)
	}
}
