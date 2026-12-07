package worker

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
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
	q := db.New(tx)
	testutil.FailErr(t, "insert first session landed change", insertLandedChangeTx(ctx, q, obligation.Plan{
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
	testutil.FailErr(t, "insert second session landed change", insertLandedChangeTx(ctx, q, obligation.Plan{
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
		history := make(map[api.FileEditKey]*fileHistory)

		for step := range 100 {
			root := roots[rng.IntN(len(roots))]
			path := fmt.Sprintf("p%d.txt", rng.IntN(numPaths))
			key := api.FileEditKey{RootID: root, Path: path}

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
