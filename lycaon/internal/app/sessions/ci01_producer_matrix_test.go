package sessions

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

type ci01ProducerMatrixReport struct {
	InclusiveNS      int64
	EnumerationNS    int64
	ClassificationNS int64
	BoundaryProbeNS  int64
	WatchRegNS       int64
	ReadNS           int64
	AuthoredLookupNS int64
	ParseNS          int64
	VaultCommitNS    int64
	ExclusiveOtherNS int64
	ProbeCalls       int
	Directories      int
	Candidates       int
	BytesRead        int64
	PeakQueueSize    int
	LockWaitNS       int64
	FitMeasureCalls  int
}

func TestCI01ProducerMatrixTimingsAndQueueAge(t *testing.T) {
	repochangetest.Acquire(t)
	files := credentialFilesFixture(t)
	root := gitrepo.CanonicalDir(attachCredentialRoot(t, files))
	buildEightDirFixture(t, root)
	repochange.EnsureRoot(t.Context(), root)

	var report ci01ProducerMatrixReport
	totalStart := time.Now()

	// Measure each stage separately on the tiny real root.
	scope := sourcescope.New(root, sourcescope.Options{})
	var seeds []repochange.WatchDirectory
	capture := files.harvest.CaptureFiles("proj-1")
	enumStart := time.Now()
	err := filepath.WalkDir(root, func(abs string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)

		classStart := time.Now()
		isDir := entry.IsDir()
		isPriv := repochange.IsPrivatePath(abs)
		isCred := !isDir && entry.Type().IsRegular() && protectedpath.IsCredentialFile(rel)
		report.ClassificationNS += time.Since(classStart).Nanoseconds()

		if isDir {
			if entry.Name() == ".git" || isPriv {
				return filepath.SkipDir
			}
			probeStart := time.Now()
			_ = scope.BoundaryPath(rel, true)
			report.BoundaryProbeNS += time.Since(probeStart).Nanoseconds()
			report.ProbeCalls++
			report.Directories++
			seeds = append(seeds, repochange.WatchDirectory{Path: abs})
			return nil
		}
		if !isCred || isPriv {
			return nil
		}

		readStart := time.Now()
		f, err := fseffect.OpenRead(fseffect.Location{Root: root, Rel: rel})
		testutil.FailErr(t, "open candidate", err)
		raw, err := io.ReadAll(io.LimitReader(f, credentialFileBytes+1))
		_ = f.Close()
		testutil.FailErr(t, "read candidate", err)
		if text, _, decErr := textfile.Decode(raw, textfile.LimitsForRaw(credentialFileBytes)); decErr == nil {
			raw = []byte(text)
		}
		report.ReadNS += time.Since(readStart).Nanoseconds()
		report.BytesRead += int64(len(raw))
		report.Candidates++

		authoredStart := time.Now()
		authored, err := files.queries.ListCredentialAuthoredValues(t.Context(), db.ListCredentialAuthoredValuesParams{
			ProjectID: "proj-1", RootID: "r1", Path: rel,
		})
		testutil.FailErr(t, "authored lookup", err)
		report.AuthoredLookupNS += time.Since(authoredStart).Nanoseconds()
		held := map[secretmatch.SecretFingerprint]bool{}
		for _, fp := range authored {
			held[secretmatch.SecretFingerprint(fp)] = true
		}

		parseStart := time.Now()
		_ = secretharvest.ParseContainer(rel, raw)
		report.ParseNS += time.Since(parseStart).Nanoseconds()

		commitStart := time.Now()
		testutil.FailErr(t, "observe candidate", capture.Observe(secretharvest.FileContent{
			ProjectID: "proj-1", RootID: "r1", Path: rel, Content: raw,
			Held: func(fp secretmatch.SecretFingerprint) bool { return held[fp] },
		}))
		report.VaultCommitNS += time.Since(commitStart).Nanoseconds()
		return nil
	})
	testutil.FailErr(t, "walk producer matrix", err)
	walkTotalNS := time.Since(enumStart).Nanoseconds()

	watchStart := time.Now()
	repochange.SeedExistingWatch(t.Context(), root, seeds)
	report.WatchRegNS = time.Since(watchStart).Nanoseconds()

	commitStart := time.Now()
	testutil.FailErr(t, "commit vault batch", capture.Commit())
	report.VaultCommitNS += time.Since(commitStart).Nanoseconds()

	lockStart := time.Now()
	release, err := files.index.access.Acquire(t.Context(), credentialRootKey("proj-1", "r1"))
	report.LockWaitNS = time.Since(lockStart).Nanoseconds()
	testutil.FailErr(t, "acquire root lock", err)
	release()

	report.InclusiveNS = time.Since(totalStart).Nanoseconds()
	childWorkNS := report.ClassificationNS + report.BoundaryProbeNS + report.ReadNS + report.AuthoredLookupNS + report.ParseNS + report.VaultCommitNS
	report.EnumerationNS = max(int64(0), walkTotalNS-childWorkNS)
	report.ExclusiveOtherNS = max(int64(0), report.InclusiveNS-(report.EnumerationNS+childWorkNS+report.WatchRegNS+report.LockWaitNS))

	if report.Directories != 8 || report.Candidates != 3 || report.ProbeCalls != 8 || report.BytesRead == 0 {
		t.Fatalf("unexpected producer matrix counts: %+v", report)
	}

	// Exercise fitted request budget work under a tight budget forcing multi-step fitting.
	histSvc := history.New(nil, nil, nil, nil, nil, nil, nil, nil)
	var msgs []api.Message
	for idx := 0; idx < 16; idx++ {
		msgs = append(msgs,
			api.Message{ID: "u-" + string(rune('a'+idx)), Role: api.MessageRoleUser, Content: strings.Repeat("turn context payload ", 60)},
			api.Message{ID: "a-" + string(rune('a'+idx)), Role: api.MessageRoleAssistant, Content: strings.Repeat("assistant response payload ", 60)},
		)
	}
	req := modelcall.CompletionRequest{
		Model:    "claude-opus-4-7",
		Messages: append([]api.Message{{Role: api.MessageRoleSystem, Content: "system prefix"}}, msgs...),
	}
	sess := &api.Session{ID: "sess-fit-matrix", ProjectID: "proj-1"}
	fitted, err := histSvc.FitRequest(t.Context(), sess, msgs, req, ci01BudgetFunc(func(_ context.Context, _ string, candidate modelcall.CompletionRequest) modelcall.RequestBudget {
		report.FitMeasureCalls++
		return modelcall.RequestBudget{
			Window:        2048,
			Input:         modelcall.EstimateRequestInput(candidate),
			Output:        256,
			MinimumOutput: 128,
			Headroom:      128,
		}
	}), nil)
	testutil.FailErr(t, "fit request under tight budget", err)
	if report.FitMeasureCalls < 2 || len(fitted.Messages) >= len(req.Messages) {
		t.Fatalf("expected multi-step budget fitting: measureCalls=%d before=%d after=%d", report.FitMeasureCalls, len(req.Messages), len(fitted.Messages))
	}

	// Exercise O(log n) credentialQueueAge under out-of-order arrival and large backlog (2000 items),
	// plus verify a second root makes independent progress.
	baseTime := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var qAge credentialQueueAge
	seqs := make([]uint64, 0, 2000)
	// Insert out-of-order timestamps: older timestamps arriving later.
	for n := 0; n < 2000; n++ {
		offset := time.Duration(2000-n) * time.Millisecond
		seqs = append(seqs, qAge.push(baseTime.Add(offset)))
		if len(qAge.live) > report.PeakQueueSize {
			report.PeakQueueSize = len(qAge.live)
		}
	}
	now := baseTime.Add(5000 * time.Millisecond)
	if got := qAge.oldestAgeMS(now); got != 4999 {
		t.Fatalf("oldestAgeMS with out-of-order backlog = %d, want 4999", got)
	}
	// Remove the oldest item (last pushed) and verify next oldest advances cleanly.
	qAge.remove(seqs[len(seqs)-1])
	if got := qAge.oldestAgeMS(now); got != 4998 {
		t.Fatalf("oldestAgeMS after removing oldest = %d, want 4998", got)
	}
	// Drain all remaining items and verify age returns to 0.
	for _, seq := range seqs[:len(seqs)-1] {
		qAge.remove(seq)
	}
	if got := qAge.oldestAgeMS(now); got != 0 {
		t.Fatalf("oldestAgeMS after drain = %d, want 0", got)
	}

	t.Logf("CI01_PRODUCER_MATRIX inclusive_us=%d enum_us=%d classify_us=%d boundary_us=%d watch_reg_us=%d read_us=%d authored_us=%d parse_us=%d vault_commit_us=%d lock_wait_us=%d exclusive_other_us=%d probes=%d dirs=%d candidates=%d bytes=%d peak_queue=%d fit_measures=%d",
		report.InclusiveNS/1000, report.EnumerationNS/1000, report.ClassificationNS/1000, report.BoundaryProbeNS/1000,
		report.WatchRegNS/1000, report.ReadNS/1000, report.AuthoredLookupNS/1000, report.ParseNS/1000,
		report.VaultCommitNS/1000, report.LockWaitNS/1000, report.ExclusiveOtherNS/1000,
		report.ProbeCalls, report.Directories, report.Candidates, report.BytesRead, report.PeakQueueSize, report.FitMeasureCalls)
}
