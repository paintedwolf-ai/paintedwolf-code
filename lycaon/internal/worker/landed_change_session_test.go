package worker

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fileedit"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInsertLandedChangeAccumulatesSessionPathDeltas(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "landed-session.db")
	testdbseed.InsertProject(t, sqlDB, testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, sqlDB, "sess-landed", testdbseed.DefaultProjectID)

	root := t.TempDir()
	now := timelayout.Format(time.Now().UTC())
	for _, jobID := range []string{"job-land-1", "job-land-2"} {
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (
			id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at
		) VALUES (?, ?, 'sess-landed', 'implementer', 'complete', 'p', 'b', ?)`,
			jobID, testdbseed.DefaultProjectID, now)
		testutil.FailErr(t, "insert worker job", err)
	}

	manifest := api.ScanExecutionManifest{DefinitionFingerprint: "def-fp-1"}
	tx, err := sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin tx", err)
	defer func() { _ = tx.Rollback() }()
	testutil.FailErr(t, "insert first session landed change", insertLandedChangeTx(ctx, tx, obligation.Plan{
		ID:                   "lc-1",
		WorkerJobID:          "job-land-1",
		CanonicalPath:        root,
		SessionID:            "sess-landed",
		ChangedPaths:         []string{"a.go", "b.go"},
		Required:             true,
		PathScoped:           true,
		ScanID:               "scan-land-1",
		AssessmentID:         "assess-land-1",
		ScannerID:            "lycaon-sast",
		ExecutionManifest:    manifest,
		ExecutionFingerprint: "exec-fp-1",
		FingerprintScheme:    "v1",
	}))
	testutil.FailErr(t, "insert second session landed change", insertLandedChangeTx(ctx, tx, obligation.Plan{
		ID:                   "lc-2",
		WorkerJobID:          "job-land-2",
		CanonicalPath:        root,
		SessionID:            "sess-landed",
		ChangedPaths:         []string{"c.go"},
		DeletedPaths:         []string{"b.go"},
		Required:             true,
		PathScoped:           true,
		ScanID:               "scan-land-2",
		AssessmentID:         "assess-land-2",
		ScannerID:            "lycaon-sast",
		ExecutionManifest:    manifest,
		ExecutionFingerprint: "exec-fp-2",
		FingerprintScheme:    "v1",
	}))
	testutil.FailErr(t, "commit tx", tx.Commit())

	var bound int
	testutil.FailErr(t, "count session scan bindings", sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM session_scan_bindings WHERE session_id = 'sess-landed'`).Scan(&bound))
	if bound != 2 {
		t.Fatalf("session scan bindings = %d, want 2", bound)
	}
	for _, tc := range []struct {
		id          string
		wantChanged string
		wantDeleted string
	}{
		{id: "lc-1", wantChanged: `["a.go","b.go"]`, wantDeleted: `[]`},
		{id: "lc-2", wantChanged: `["c.go"]`, wantDeleted: `["b.go"]`},
	} {
		var changedJSON, deletedJSON string
		testutil.FailErr(t, "read landed_changes "+tc.id, sqlDB.QueryRowContext(ctx,
			`SELECT changed_paths_json, deleted_paths_json FROM landed_changes WHERE id = ?`, tc.id).Scan(&changedJSON, &deletedJSON))
		if changedJSON != tc.wantChanged || deletedJSON != tc.wantDeleted {
			t.Fatalf("landed_changes %s = (changed=%s, deleted=%s), want (%s, %s)",
				tc.id, changedJSON, deletedJSON, tc.wantChanged, tc.wantDeleted)
		}
	}
}

func heldPromotionBytes(files []api.FileEditSnapshot) int {
	total := 0
	for _, f := range files {
		total += len(f.After)
		if f.Before != nil {
			total += len(*f.Before)
		}
	}
	return total
}

// I5 property for OverlayPromotion.Files and FilesOmitted: over generated
// sequences of snapshots (including repeated coalescing edits, reverts to
// original text, and deletions), after every step total held bytes <=
// MaxFileEditBytes, held count <= MaxFileEdits, and held + files_omitted ==
// distinct files whose final text differs from their first text.
func TestPromotionSourceFactsInvariantI5Property(t *testing.T) {
	type fileState struct {
		present bool
		text    string
	}
	type fileHistory struct {
		initial fileState
		current fileState
	}

	rng := rand.New(rand.NewPCG(0xB805, 0x0505))
	roots := []string{"r1", "r2"}
	numPaths := api.MaxFileEdits + 10

	randomText := func() string {
		var size int
		switch rng.IntN(6) {
		case 0:
			size = 0
		case 1:
			size = 1 + rng.IntN(32)
		case 2:
			size = api.MaxFileEditBytes / 8
		case 3:
			size = api.MaxFileEditBytes/2 + rng.IntN(3) - 1
		case 4:
			size = api.MaxFileEditBytes + rng.IntN(3) - 1
		default:
			size = api.MaxFileEditBytes + api.MaxFileEditBytes/4
		}
		if size < 0 {
			size = 0
		}
		return strings.Repeat(string(byte('a'+rng.IntN(26))), size)
	}

	for trial := range 20 {
		var facts promotionSourceFacts
		history := make(map[fileedit.Key]*fileHistory)

		for step := range 100 {
			root := roots[rng.IntN(len(roots))]
			path := fmt.Sprintf("p%d.txt", rng.IntN(numPaths))
			key := fileedit.Key{RootID: root, Path: path}

			h, exists := history[key]
			if !exists {
				var init fileState
				if rng.IntN(2) == 0 {
					init = fileState{present: true, text: randomText()}
				}
				h = &fileHistory{initial: init, current: init}
				history[key] = h
			}

			var next fileState
			switch rng.IntN(10) {
			case 0, 1:
				next = h.initial
			case 2:
				next = fileState{present: false}
			default:
				next = fileState{present: true, text: randomText()}
			}

			snap := api.FileEditSnapshot{RootID: root, Path: path}
			if h.current.present {
				before := h.current.text
				snap.Before = &before
			}
			if next.present {
				snap.After = next.text
			} else {
				snap.Deleted = true
			}
			h.current = next

			facts.recordFile(snap)
			promo := facts.overlayPromotion()

			var heldFiles []api.FileEditSnapshot
			var omitted int
			if promo != nil {
				heldFiles = promo.Files
				omitted = promo.FilesOmitted
			}

			if gotBytes := heldPromotionBytes(heldFiles); gotBytes > api.MaxFileEditBytes {
				t.Fatalf("trial %d step %d: held promotion bytes %d > MaxFileEditBytes %d", trial, step, gotBytes, api.MaxFileEditBytes)
			}
			if len(heldFiles) > api.MaxFileEdits {
				t.Fatalf("trial %d step %d: held promotion count %d > MaxFileEdits %d", trial, step, len(heldFiles), api.MaxFileEdits)
			}
			changed := 0
			for _, fh := range history {
				if fh.initial != fh.current {
					changed++
				}
			}
			if len(heldFiles)+omitted != changed {
				t.Fatalf("trial %d step %d: held(%d)+files_omitted(%d)=%d != distinct changed(%d)",
					trial, step, len(heldFiles), omitted, len(heldFiles)+omitted, changed)
			}
		}
	}
}

// End-to-end stored-row proof for BR05: runs a landing through the real
// registered tool handler (MergeService + formatOverlayPromoteHostContent +
// ToolInvocationOut), commits the actual api.Message row to SQLite via
// transcript.Service.Append, reloads the persisted row from the transcript
// store, and measures the reloaded row's serialized JSON with its real Content
// and OverlayPromotion.
func TestPromoteOverlayStoredTranscriptRowBoundedEndToEnd(t *testing.T) {
	runStoredPromotion := func(t *testing.T, count, fileBytes int) (api.Message, int, int) {
		t.Helper()
		ctx := t.Context()
		h := overlayNewDispositionHarness(t, nil)
		edits := make(map[string][]byte, count)
		body := []byte(strings.Repeat("x", fileBytes))
		for i := range count {
			edits[fmt.Sprintf("books/book-%02d.txt", i+1)] = body
		}
		_, _, handle := h.createWorkerAndRound(t, "w-books", "implementer", "write", "job-books-e2e", []string{"books/**"}, edits)

		invOut := &tools.ToolInvocationOut{}
		args := map[string]any{"overlay_id": handle}
		content, err := decideByRow(t, h.sqlDB, h.merge, h.ops, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: h.parent, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-promote-e2e", UserTurn: 1},
			Source:   tools.InvocationSource{ActiveRootID: h.rootID, Roots: []projectroot.RootRef{{ID: h.rootID, Path: h.primary, IsPrimary: true}}},
			Effects:  tools.InvocationEffects{Out: invOut},
		}, recordrelations.Landings, args)
		testutil.FailErr(t, "land", err)
		if !strings.Contains(content, handle) || !strings.Contains(content, "books/book-01.txt") {
			t.Fatalf("the landing reports %q", content)
		}

		if len(invOut.ChangedFiles.Paths) != count || !invOut.FilesChanged() {
			t.Fatalf("the call changed %v, want %d files", invOut.ChangedFiles.Paths, count)
		}

		repos := sessionstore.NewSQL(h.sqlDB)
		transcriptSvc := transcript.New(repos.Sessions, repos.Transcript, repos.Turns, repos.People, nil)
		msg := api.Message{
			ID:        "msg-promote-e2e",
			Role:      api.MessageRoleTool,
			Origin:    api.MessageOriginTool,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierUntrusted,
			Content:   content,
			CreatedAt: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC),
			ToolResult: &api.ToolResult{
				Tool:             toolcontract.ToolCommand,
				ToolCallID:       "call-promote-e2e",
				ToolArgs:         args,
				Content:          content,
				Outcome:          api.ToolResultOutcomeCompleted,
				DisplaySubject:   invOut.DisplaySubject,
				Completion:       invOut.Completion,
				OverlayPromotion: invOut.OverlayPromotion,
				FileEdits:        invOut.FileEdits,
				FileEditsOmitted: invOut.OmittedEdits.Count,
			},
		}
		testutil.FailErr(t, "append transcript row", transcriptSvc.Append(ctx, h.parent, msg))

		reloaded, err := repos.Transcript.GetMessage(ctx, h.parent, msg.ID)
		testutil.FailErr(t, "reload persisted transcript row", err)
		if reloaded.ToolResult == nil {
			t.Fatal("reloaded row missing ToolResult")
		}
		if reloaded.ToolResult.Content != content {
			t.Fatalf("reloaded ToolResult.Content mismatch: got %d bytes, want %d bytes", len(reloaded.ToolResult.Content), len(content))
		}
		rawMsg, err := json.Marshal(reloaded)
		testutil.FailErr(t, "marshal reloaded message", err)
		rawResult, err := json.Marshal(reloaded.ToolResult)
		testutil.FailErr(t, "marshal reloaded tool_result", err)
		return reloaded, len(rawMsg), len(rawResult)
	}

	const largeCount = 7
	sizeNearBound := api.MaxFileEditBytes + api.MaxFileEditBytes/2 // 768 KiB (~750 KB)
	sizeTriple := api.MaxFileEditBytes * 3                         // 1.5 MiB

	nearMsg, nearMsgBytes, nearResultBytes := runStoredPromotion(t, largeCount, sizeNearBound)
	tripleMsg, tripleMsgBytes, tripleResultBytes := runStoredPromotion(t, largeCount, sizeTriple)

	for name, msg := range map[string]api.Message{"7x768KiB": nearMsg, "7x1.5MiB": tripleMsg} {
		promo := msg.ToolResult.OverlayPromotion
		if promo == nil {
			t.Fatalf("%s: reloaded OverlayPromotion is nil, want FilesOmitted=%d", name, largeCount)
		}
		if len(promo.Files) != 0 {
			t.Fatalf("%s: reloaded retained %d files, want 0", name, len(promo.Files))
		}
		if promo.FilesOmitted != largeCount {
			t.Fatalf("%s: reloaded FilesOmitted = %d, want %d", name, promo.FilesOmitted, largeCount)
		}
	}
	if nearResultBytes != tripleResultBytes {
		t.Fatalf("reloaded ToolResult serialized bytes depend on promoted bytes: 7x768KiB=%d 7x1.5MiB=%d", nearResultBytes, tripleResultBytes)
	}
	if nearMsgBytes != tripleMsgBytes {
		t.Fatalf("reloaded Message serialized bytes depend on promoted bytes: 7x768KiB=%d 7x1.5MiB=%d", nearMsgBytes, tripleMsgBytes)
	}
	if nearMsgBytes >= 16<<10 {
		t.Fatalf("reloaded Message serialized bytes = %d, want < %d", nearMsgBytes, 16<<10)
	}
	t.Logf("end-to-end stored transcript row (7 large files): files_omitted=%d held=%d content_bytes=%d reloaded_tool_result_bytes=%d reloaded_msg_bytes_7x768KiB=%d reloaded_msg_bytes_7x1.5MiB=%d",
		nearMsg.ToolResult.OverlayPromotion.FilesOmitted, len(nearMsg.ToolResult.OverlayPromotion.Files),
		len(nearMsg.ToolResult.Content), nearResultBytes, nearMsgBytes, tripleMsgBytes)

	projected := messageview.TranscriptMessage(nearMsg)
	if projected.ToolResult.FileEditsOmitted != largeCount || len(projected.ToolResult.PromotionPreviews) != 0 {
		t.Fatalf("projected reloaded row: FileEditsOmitted=%d previews=%d, want %d and 0",
			projected.ToolResult.FileEditsOmitted, len(projected.ToolResult.PromotionPreviews), largeCount)
	}
	var changed *api.ActionFact
	if projected.ToolResult.Action != nil {
		for i := range projected.ToolResult.Action.Facts {
			if projected.ToolResult.Action.Facts[i].Kind == api.ActionFactChanged {
				changed = &projected.ToolResult.Action.Facts[i]
				break
			}
		}
	}
	if changed == nil || changed.Files != largeCount {
		t.Fatalf("projected action changed fact = %+v, want Files=%d", changed, largeCount)
	}

	// Eight 4 KiB files through the same landing -> transcript persistence path stay inline.
	const smallCount = 8
	const smallSize = 4 << 10
	smallMsg, smallMsgBytes, _ := runStoredPromotion(t, smallCount, smallSize)
	if smallMsg.ToolResult.OverlayPromotion == nil || len(smallMsg.ToolResult.OverlayPromotion.Files) != smallCount || smallMsg.ToolResult.OverlayPromotion.FilesOmitted != 0 {
		t.Fatalf("8x4KiB reloaded promotion = %+v, want %d inline files and 0 omitted", smallMsg.ToolResult.OverlayPromotion, smallCount)
	}
	t.Logf("end-to-end stored transcript row (8x4KiB files): held=%d files_omitted=%d reloaded_msg_bytes=%d",
		len(smallMsg.ToolResult.OverlayPromotion.Files), smallMsg.ToolResult.OverlayPromotion.FilesOmitted, smallMsgBytes)
}
