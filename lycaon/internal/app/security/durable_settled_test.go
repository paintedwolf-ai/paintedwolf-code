package security

import (
	"path/filepath"
	"strings"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/watch"
)

// The host still compares and runs what an open watch says, so a sweep leaves
// it. No later sweep comes by when it ends.
func TestAWatchOpenDuringTheSweepIsScreenedWhenItEnds(t *testing.T) {
	r := newRecordedResults(t)
	ctx := t.Context()
	const token = "orchard-watched-token-7e30"
	watches := watch.NewStore(r.store.DB(), nil, watch.ProjectRootAuthority(r.store.DB()))
	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: "root-1"}
	registered, err := watches.Register(ctx, watch.RegisterRequest{
		Owner: owner, Conditions: []awaitstore.Condition{{Kind: watch.ConditionProcessDone, Handles: []string{"command-1"}}},
		Standing: &watch.StandingDraft{Name: "Nightly", Prompt: "Sign in with " + token},
	})
	testutil.FailErr(t, "register a watch", err)
	r.learn("Watched token", token)
	r.service.SweepSessionTree(ctx, "root-1", 1)
	if len(r.copiesOf(token)) == 0 {
		t.Fatal("the sweep changed an open watch")
	}
	_, err = watches.Cancel(ctx, owner, registered.Handle)
	testutil.FailErr(t, "end the watch", err)
	r.assertGone(token)
}

// Another chat can retain the same text without knowing what was masked in it.
func TestAMaskedOutputFileStaysMaskedWhenItsTextIsRetainedAgain(t *testing.T) {
	r := newRecordedResults(t)
	const token = "orchard-retained-again-token-13bc"
	body := strings.Repeat("public line\n", 20) + token
	file := r.retainOutputFile("first", body)
	r.learn("Retained token", token)
	r.service.SweepSessionTree(t.Context(), "root-1", 1)
	host := project.HostDataDir(r.dataDir, testdbseed.DefaultProjectID)
	again := tooloutput.WireSpillToolOutput(t.Context(), host, tooloutput.Screened(body), 64, 0)
	if filepath.Join(host, again.SpillPath) != file {
		t.Fatalf("the text was retained as %q", again.SpillPath)
	}
	if strings.Contains(r.outputFile(file), token) {
		t.Error("the output file holds the token again")
	}
}
