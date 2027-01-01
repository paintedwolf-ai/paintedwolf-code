//go:build integration

package cadence

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func occupyScanner(t *testing.T, store *scanbase.SQLStore, canonical, scannerID string) string {
	t.Helper()
	busy := authorityScan("busy-"+scannerID, "busy-"+scannerID, canonical, "busy-snapshot", scannerID, api.ScanTargetPaths, nil)
	busy.Trigger = api.ScanTriggerWriteBurst
	testutil.FailErr(t, "occupy "+scannerID, store.Runs.Insert(t.Context(), busy, []string{"main.go"}, ""))
	return busy.ID
}

func finishBusyScan(t *testing.T, cadence *Service, store *scanbase.SQLStore, scanID string) {
	t.Helper()
	claimed, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim busy scan", err)
	if claimed.ID != scanID {
		t.Fatalf("claimed %s, want the busy scan %s", claimed.ID, scanID)
	}
	won, err := store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{})
	testutil.FailErr(t, "complete busy scan", err)
	if !won {
		t.Fatalf("busy scan %s completion lost", scanID)
	}
	completed, err := store.Reads.Get(t.Context(), scanID)
	testutil.FailErr(t, "read busy scan", err)
	cadence.OnTerminal(t.Context(), *completed)
	cadence.Tick(t.Context())
}

func memberPhases(pass scanbase.FullPass) map[string]api.FullPassMemberPhase {
	out := make(map[string]api.FullPassMemberPhase, len(pass.Members))
	for _, member := range pass.Members {
		out[member.ScannerID] = member.Phase
	}
	return out
}

func requireOneGeneration(t *testing.T, pass scanbase.FullPass) {
	t.Helper()
	snapshot := ""
	for _, member := range pass.Members {
		scan := member.Scan
		if member.Phase != api.FullPassMemberStarted || scan == nil {
			t.Fatalf("member %s = %+v, want started", member.ScannerID, member)
		}
		if scan.AssessmentID != pass.ID || scan.TargetKind != api.ScanTargetFull {
			t.Fatalf("member scan %+v, want a full scan of pass %s", scan, pass.ID)
		}
		if snapshot == "" {
			snapshot = scan.SourceSnapshotID
		}
		if scan.SourceSnapshotID != snapshot {
			t.Fatalf("pass members read %q and %q, want one generation", snapshot, scan.SourceSnapshotID)
		}
	}
}

func attachedCadence(t *testing.T) (*Service, *scanbase.SQLStore, string, string) {
	t.Helper()
	cadence, store := newTestCadence(t, newTestClock())
	dir := t.TempDir()
	seedNonEmptyProject(t, dir)
	testutil.FailErr(t, "attach", cadence.BaselineRoot(t.Context(), dir))
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical path", err)
	return cadence, store, dir, canonical
}

func TestFullPassWaitsForABusyScannerThenStartsTogether(t *testing.T) {
	cadence, store, dir, canonical := attachedCadence(t)
	busy := occupyScanner(t, store, canonical, "lycaon-sast")

	pass, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "request full", err)
	if pass.Started() || len(pass.ScanIDs()) != 0 || pass.Finished() {
		t.Fatalf("pass started while a member was busy: %+v", pass)
	}
	want := map[string]api.FullPassMemberPhase{
		"lycaon-sast":    api.FullPassMemberWaitingForScanner,
		"lycaon-sca":     api.FullPassMemberWaitingForPass,
		"lycaon-secrets": api.FullPassMemberWaitingForPass,
	}
	if got := memberPhases(pass); len(got) != len(want) || got["lycaon-sast"] != want["lycaon-sast"] ||
		got["lycaon-sca"] != want["lycaon-sca"] || got["lycaon-secrets"] != want["lycaon-secrets"] {
		t.Fatalf("waiting phases = %v, want %v", got, want)
	}
	if roots := (rootDispatcher{c: cadence}).dueRoots(t.Context()); len(roots) != 0 {
		t.Fatalf("a waiting pass reads as startable for %v; the cadence would spin", roots)
	}
	if delay := testNextWake(t.Context(), cadence, time.Minute); delay != time.Minute {
		t.Fatalf("a waiting pass reads as due in %s; the cadence would spin", delay)
	}
	waiting, err := cadence.SecurityOverview(t.Context(), dir, nil, []string{dir})
	testutil.FailErr(t, "overview while waiting", err)
	if waiting.Running == nil || waiting.Running.AssessmentID != pass.ID || waiting.Running.StartedAt != nil {
		t.Fatalf("overview while waiting = %+v", waiting.Running)
	}
	owed, err := store.FullPasses.OwedPassesForPath(t.Context(), canonical)
	testutil.FailErr(t, "pass owed", err)
	if len(owed) == 0 {
		t.Fatal("a waiting pass must keep scan_done from reading as settled")
	}

	finishBusyScan(t, cadence, store, busy)
	started, err := store.FullPasses.FullPass(t.Context(), pass.ID)
	testutil.FailErr(t, "read started pass", err)
	if !started.Started() || len(started.ScanIDs()) != 3 {
		t.Fatalf("pass after the busy scanner finished = %+v, want every member started", started)
	}
	requireOneGeneration(t, *started)

	completeCadenceScans(t, cadence, store)
	after, err := cadence.SecurityOverview(t.Context(), dir, nil, []string{dir})
	testutil.FailErr(t, "overview after", err)
	if after.Running != nil || after.LastFull == nil || after.LastFull.AssessmentID != pass.ID || after.LastFull.CompletedAt == nil {
		t.Fatalf("overview after the pass = running %+v last %+v", after.Running, after.LastFull)
	}
	owed, err = store.FullPasses.OwedPassesForPath(t.Context(), canonical)
	testutil.FailErr(t, "pass owed after", err)
	if len(owed) != 0 {
		t.Fatalf("a finished pass is still owed: %+v", owed)
	}
}

func TestFullPassRequestWidensAPassThatHasNotStarted(t *testing.T) {
	cadence, store, dir, canonical := attachedCadence(t)
	busy := occupyScanner(t, store, canonical, "lycaon-sast")

	first, err := cadence.RequestFull(t.Context(), dir, []string{"lycaon-sast"}, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "first request", err)
	second, err := cadence.RequestFull(t.Context(), dir, []string{"lycaon-sca"}, api.ScanTriggerScanPack, scanbase.FullScanContext{})
	testutil.FailErr(t, "second request", err)
	if second.ID != first.ID {
		t.Fatalf("second request recorded pass %s, want it to widen %s", second.ID, first.ID)
	}
	if got := strings.Join(second.ScannerIDs(), ","); got != "lycaon-sast,lycaon-sca" {
		t.Fatalf("widened members = %s", got)
	}

	finishBusyScan(t, cadence, store, busy)
	started, err := store.FullPasses.FullPass(t.Context(), first.ID)
	testutil.FailErr(t, "read widened pass", err)
	requireOneGeneration(t, *started)
	for _, member := range started.Members {
		if member.Scan.Trigger != first.Trigger {
			t.Fatalf("member %s trigger = %s, want pass trigger %s", member.ScannerID, member.Scan.Trigger, first.Trigger)
		}
	}
}

func TestFullPassRequestBeyondAStartedPassRecordsAnotherThatWaits(t *testing.T) {
	cadence, store, dir, _ := attachedCadence(t)

	first, err := cadence.RequestFull(t.Context(), dir, []string{"lycaon-sast"}, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "first request", err)
	if !first.Started() {
		t.Fatalf("an idle scanner's pass did not start: %+v", first)
	}
	joined, err := cadence.RequestFull(t.Context(), dir, []string{"lycaon-sast"}, api.ScanTriggerScanPack, scanbase.FullScanContext{})
	testutil.FailErr(t, "covered request", err)
	if joined.ID != first.ID {
		t.Fatalf("a covered request recorded pass %s, want it to join %s", joined.ID, first.ID)
	}

	second, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "wider request", err)
	if second.ID == first.ID || second.Started() {
		t.Fatalf("a wider request = %+v, want a new pass waiting for the running one", second)
	}
	if phase := memberPhases(second)["lycaon-sast"]; phase != api.FullPassMemberWaitingForScanner {
		t.Fatalf("sast phase = %s, want it waiting for its running scan", phase)
	}
	overview, err := cadence.SecurityOverview(t.Context(), dir, nil, []string{dir})
	testutil.FailErr(t, "overview", err)
	if overview.Running == nil || overview.Running.AssessmentID != second.ID {
		t.Fatalf("overview running = %+v, want the newest pass", overview.Running)
	}

	completeCadenceScans(t, cadence, store)
	finished, err := store.FullPasses.FullPass(t.Context(), second.ID)
	testutil.FailErr(t, "read second pass", err)
	if !finished.Finished() {
		t.Fatalf("second pass did not finish: %+v", finished)
	}
	requireOneGeneration(t, *finished)
	for _, member := range finished.Members {
		if member.ScannerID == "lycaon-sast" && member.Scan.ID != first.ScanIDs()[0] {
			t.Fatalf("unchanged source reran sast: %s, want reused scan %s", member.Scan.ID, first.ScanIDs()[0])
		}
	}
	original, err := store.Reads.Get(t.Context(), first.ScanIDs()[0])
	testutil.FailErr(t, "read reused execution provenance", err)
	if original.AssessmentID != first.ID {
		t.Fatalf("stored execution assessment = %s, want original %s", original.AssessmentID, first.ID)
	}
}

func TestFullPassGoesOnWithoutAMemberDeselectedWhileWaiting(t *testing.T) {
	cadence, store, dir, canonical := attachedCadence(t)
	busy := occupyScanner(t, store, canonical, "lycaon-sast")
	pass, err := cadence.RequestFull(t.Context(), dir, nil, api.ScanTriggerManual, scanbase.FullScanContext{})
	testutil.FailErr(t, "request full", err)

	registry := cadence.Registry.(*scantest.MockRegistry)
	kept := registry.Scanners[:0]
	for _, scanner := range registry.Scanners {
		if scanner.ID() != "lycaon-sca" {
			kept = append(kept, scanner)
		}
	}
	registry.Scanners = kept
	finishBusyScan(t, cadence, store, busy)
	completeCadenceScans(t, cadence, store)

	finished, err := store.FullPasses.FullPass(t.Context(), pass.ID)
	testutil.FailErr(t, "read pass", err)
	phases := memberPhases(*finished)
	if phases["lycaon-sca"] != api.FullPassMemberNotStarted ||
		phases["lycaon-sast"] != api.FullPassMemberStarted || phases["lycaon-secrets"] != api.FullPassMemberStarted {
		t.Fatalf("phases after deselection = %v", phases)
	}
	if !finished.Finished() {
		t.Fatalf("pass without its deselected member did not finish: %+v", finished)
	}
	if coverage := finished.Wire().CoverageStatus; coverage != api.ScanCoveragePartial {
		t.Fatalf("coverage = %s, want partial for a pass that ran less than it asked for", coverage)
	}
}

// A pass freezes the roots it must cover, so it is not recorded while the
// projects cannot be read.
func TestFullPassIsNotRecordedWithoutItsRoots(t *testing.T) {
	cadence, store, dir, canonical := attachedCadence(t)
	unread := errors.New("projects unread")
	cadence.RootVisible = func(context.Context, string, string) (bool, error) { return true, nil }
	cadence.RootIdentity = func(context.Context, string, string) (scanbase.RequiredRoot, bool, error) {
		return scanbase.RequiredRoot{}, false, unread
	}
	_, err := cadence.RequestFull(t.Context(), dir, []string{"lycaon-sast"}, api.ScanTriggerManual, scanbase.FullScanContext{ProjectID: "p"})
	if !errors.Is(err, unread) {
		t.Errorf("request error = %v, want the failed read", err)
	}
	passes, err := store.FullPasses.ListPassesWithScansForProject(t.Context(), "p", scanbase.PassStatusOptions{})
	testutil.FailErr(t, "list passes", err)
	rootless, err := store.FullPasses.PassGaps(t.Context(), "", "", "", canonical)
	testutil.FailErr(t, "list passes without roots", err)
	if len(passes) != 0 || len(rootless) != 0 {
		t.Errorf("passes = %+v, without roots = %v, want none", passes, rootless)
	}
}

// A session's proof waits until what the session may see can be read. A stored
// "withheld" would keep the session's gate closed for good.
func TestProofWaitsUntilVisibilityCanBeRead(t *testing.T) {
	cadence, store, dir, canonical := attachedCadence(t)
	cadence.RootIdentity = func(context.Context, string, string) (scanbase.RequiredRoot, bool, error) {
		return scanbase.RequiredRoot{RootID: "root-own", Incarnation: "v1", CanonicalPath: canonical}, true, nil
	}
	unread := true
	cadence.RootVisible = func(_ context.Context, sessionID, _ string) (bool, error) {
		if unread && sessionID == "sess-a" {
			return false, errors.New("session unread")
		}
		return true, nil
	}
	var pass scanbase.FullPass
	for _, sessionID := range []string{"sess-a", "sess-b"} {
		testdbseed.InsertSession(t, store.DB(), sessionID, testdbseed.DefaultProjectID)
		var err error
		pass, err = cadence.RequestFull(t.Context(), dir, []string{"lycaon-sast"}, api.ScanTriggerManual,
			scanbase.FullScanContext{ProjectID: testdbseed.DefaultProjectID, SessionID: sessionID})
		testutil.FailErr(t, "request full for "+sessionID, err)
	}
	proofs := func(sessionID string) (out []scanbase.PassRootProof) {
		t.Helper()
		all, err := store.FullPasses.ListPassRootProofs(t.Context(), pass.ID)
		testutil.FailErr(t, "list proofs", err)
		for _, proof := range all {
			if proof.Audience == scanbase.SessionProofAudience(sessionID) {
				out = append(out, proof)
			}
		}
		return out
	}

	completeCadenceScans(t, cadence, store)
	if got := proofs("sess-a"); len(got) != 0 {
		t.Fatalf("proofs while the session is unread = %+v, want none", got)
	}
	if got := proofs("sess-b"); len(got) != 1 || !got[0].Complete {
		t.Fatalf("proofs of the other session = %+v, want one complete", got)
	}
	unread = false
	cadence.Tick(t.Context())
	if got := proofs("sess-a"); len(got) != 1 || !got[0].Complete || got[0].Withheld {
		t.Fatalf("proofs once the session is read = %+v, want one complete", got)
	}
}

// The other root of a pass may start while the pass's own root is still busy.
// The own root joins when it is free, and only its scan completes its assessment.
func TestFullPassOwnRootJoinsAfterAnotherRootStarted(t *testing.T) {
	cadence, store, dir, canonical := attachedCadence(t)
	other := t.TempDir()
	seedNonEmptyProject(t, other)
	testutil.FailErr(t, "attach other root", cadence.BaselineRoot(t.Context(), other))
	otherCanonical, err := scanbase.CanonicalPath(other)
	testutil.FailErr(t, "canonical other root", err)
	roots := map[string]scanbase.RequiredRoot{
		canonical:      {RootID: "root-own", Incarnation: "v1"},
		otherCanonical: {RootID: "root-other", Incarnation: "v1"},
	}
	cadence.RootVisible = func(context.Context, string, string) (bool, error) { return true, nil }
	cadence.RootIdentity = func(_ context.Context, _, path string) (scanbase.RequiredRoot, bool, error) {
		root, ok := roots[path]
		return root, ok, nil
	}
	busy := occupyScanner(t, store, canonical, "lycaon-sast")
	pass, err := cadence.RequestFull(t.Context(), dir, []string{"lycaon-sast"}, api.ScanTriggerManual,
		scanbase.FullScanContext{ProjectID: "p", AdditionalRootPaths: []string{other}})
	testutil.FailErr(t, "request full", err)
	paths := func() []string {
		t.Helper()
		scans, err := store.FullPasses.PassScans(t.Context(), pass.ID)
		testutil.FailErr(t, "pass scans", err)
		var out []string
		for _, scan := range scans {
			out = append(out, scan.CanonicalPath)
		}
		slices.Sort(out)
		return out
	}
	if got := paths(); !slices.Equal(got, []string{otherCanonical}) {
		t.Fatalf("scans while the own root is busy = %v, want %s alone", got, otherCanonical)
	}

	finishBusyScan(t, cadence, store, busy)
	want := []string{canonical, otherCanonical}
	slices.Sort(want)
	if got := paths(); !slices.Equal(got, want) {
		t.Fatalf("scans after the own root was free = %v, want %v", got, want)
	}

	complete := func() (done bool) {
		t.Helper()
		testutil.FailErr(t, "read assessment", store.DB().QueryRowContext(t.Context(),
			"SELECT is_complete FROM security_assessments WHERE id = ?", pass.ID).Scan(&done))
		return done
	}
	first, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim other root", err)
	if first.CanonicalPath != otherCanonical {
		t.Fatalf("claimed %s first, want %s", first.CanonicalPath, otherCanonical)
	}
	_, err = store.Runs.MarkComplete(t.Context(), first, &scanoutput.Result{})
	testutil.FailErr(t, "complete other root", err)
	if complete() {
		t.Fatal("the other root's scan completed the own root's assessment")
	}
	completeCadenceScans(t, cadence, store)
	if !complete() {
		t.Fatal("the assessment did not complete with its own root's scan")
	}
}
