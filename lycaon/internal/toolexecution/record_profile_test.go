package toolexecution

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// Admission after a card intersects the current profile with the one that
// opened the command. Changing one operation does not revoke the others.
func TestRecordCommitRequiresBothLiveAndFrozenOperations(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load profiles", err)
	i := slices.IndexFunc(profiles, func(p sandbox.ToolProfile) bool { return p.ID == "coordinator" })
	if i < 0 {
		t.Fatal("missing coordinator profile")
	}
	live := profiles[i]
	boundary := sandbox.NewBoundary(sandbox.Config{}, profiles)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return []sandbox.ToolProfile{live} })
	r := &Records{}
	r.SetWrites(RecordWrites{Profiles: boundary, Current: func(_ context.Context, tc tools.ToolContext) (tools.ToolContext, error) { return tc, nil }})
	c := recordCommit{r: r}
	c.tc.Identity.Agent, c.tc.Identity.SessionID = live.ID, "session"
	session := sandbox.WithSessionID(t.Context(), "session")
	ctx, err := boundary.WithToolProfileSnapshot(session, live.ID)
	testutil.FailErr(t, "pin profile", err)
	check := func(ctx context.Context, denied string) {
		t.Helper()
		for _, op := range []string{"workers.insert", "workers.stop", "workers.results_ahead"} {
			_, err := c.admit(ctx, []recordrelations.WriteRequest{{Relation: recordrelations.Workers, Operation: op}})
			if op != denied {
				testutil.FailErr(t, op, err)
				continue
			}
			var refused *recordrelations.RequestInvalidError
			if !errors.As(err, &refused) || refused.Reason != string(recordrelations.ReasonOperationDenied) {
				t.Fatalf("%s: %v", op, err)
			}
		}
	}
	check(ctx, "")
	for _, op := range []string{"workers.insert", "workers.stop", "workers.results_ahead"} {
		live.DenyRecordWriteOperations = []string{op}
		check(ctx, op)
		narrowed, err := boundary.WithToolProfileSnapshot(session, live.ID)
		testutil.FailErr(t, "pin narrower profile", err)
		live.DenyRecordWriteOperations = nil
		check(narrowed, op)
		check(ctx, "")
	}
}
