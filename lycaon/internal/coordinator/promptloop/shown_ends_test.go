package promptloop

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// Storing a result settles the ends the model can read in it. An end that was
// cut off or refused for its size stays owed.
func TestAnEndTheStoredResultLostStaysOwed(t *testing.T) {
	const limit = 1024
	list := `{"scans":[` + strings.TrimSuffix(strings.Repeat(`{"status":"complete"},`, 200), ",") + `]}`
	solid := fmt.Sprintf(`{"identity":%q}`, strings.Repeat("a", 2*limit))
	const short = `{"status":"complete"}`
	for name, tc := range map[string]struct {
		body, raw string
		owed      []string
	}{
		"whole":             {short, "", nil},
		"a cut list":        {list, "", []string{"listed"}},
		"cut text":          {strings.Repeat("line\n", limit), "", []string{"listed"}},
		"refused":           {solid, "", []string{"listed", "stated"}},
		"a cut raw list":    {short, list, []string{"listed"}},
		"refused raw bytes": {short, solid, []string{"listed", "stated"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			storage := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := storage.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			tx, err := storage.DB().BeginTx(ctx, nil)
			testutil.FailErr(t, "begin", err)
			for _, id := range []string{"listed", "stated"} {
				testutil.FailErr(t, "owe "+id, owedresults.OpenTx(ctx, tx, sess.ID, owedresults.Occurrence{Kind: owedresults.KindScan, SourceID: id}, time.Now()))
			}
			testutil.FailErr(t, "commit", tx.Commit())

			var out tools.ToolInvocationOut
			out.AddShownEnd(owedresults.KindScan.End("listed"))
			out.AddLastingEnd(owedresults.KindScan.End("stated"))
			row := api.Message{
				ID: "result", Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Content: tc.body, ShownEnds: out.ShownEnds,
				ToolResult: &api.ToolResult{Tool: "scan_list", ToolCallID: "call", Content: tc.body, Outcome: api.ToolResultOutcomeCompleted},
			}
			var transient *api.Message
			if tc.raw != "" {
				raw := deliveryCopy(&row)
				raw.Content, raw.ToolResult.Content = tc.raw, tc.raw
				transient = &raw
			}
			loop, _ := newFramingBoundaryPromptLoop(t, limit)
			st := &promptLoopTurnState{limits: settings.SessionLimits{MaxToolResultBytes: limit}}
			testutil.FailErr(t, "finish the row", loop.Batch.enrichToolRow(ctx, sess.ID, sess, "scan_list", nil, &row, &transient, false, toolPresentation{}, st))
			testutil.FailErr(t, "store the row", storage.Transcript.AppendMessages(ctx, sess.ID, row))

			open, err := owedresults.Open(ctx, storage.DB(), sess.ID)
			testutil.FailErr(t, "read what is owed", err)
			var owed []string
			for _, left := range open {
				owed = append(owed, left.SourceID)
			}
			slices.Sort(owed)
			if !slices.Equal(owed, tc.owed) {
				t.Fatalf("still owed %v, want %v", owed, tc.owed)
			}
		})
	}
}

// A result that takes over the ends of another can lose them when it is cut.
func TestTakenEndsDoNotLast(t *testing.T) {
	var out tools.ToolInvocationOut
	out.AddLastingEnd(owedresults.KindProcess.End("command"))
	if taken := out.TakeShownEnds(); len(taken) != 1 || len(owedresults.StillShown(taken, api.ResultCut)) != 0 {
		t.Fatalf("taken ends = %+v", taken)
	}
}
