package sourceledger

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

func insertStoredMessage(t *testing.T, store *Store, id string, ord int64, role api.MessageRole, visibility api.MessageVisibility, signal, resultJSON string) {
	t.Helper()
	testdbseed.InsertSessionEntry(t, store.sqlDB, "entry-"+id, "s1", ord)
	_, err := store.sqlDB.ExecContext(t.Context(), `
		INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority,
		 trust_tier, visibility, host_signal_id, tool_result_json, ord, ts)
		VALUES (?, ?, 's1', ?, 'text', 'unknown', 'unknown', 'unknown', ?, ?, NULLIF(?, ''), ?, ?)
	`, id, "entry-"+id, role, visibility, signal, resultJSON, ord, timelayout.Format(time.Now().UTC().Add(time.Hour)))
	testutil.FailErr(t, "insert message", err)
}

// What the agent is owed survives a stop of the app at any moment: a finding
// that its result could not state is reported by the next process, until the
// chat shows that the agent had it.
func TestAStopKeepsAFindingForTheAgent(t *testing.T) {
	signal := func(toolCallID string) string { return "report:" + toolCallID }
	for _, settled := range []bool{true, false} {
		for _, lost := range []bool{true, false} {
			for _, published := range []bool{true, false} {
				for _, since := range []string{"nothing", "the report", "an unanswered turn", "an answered turn"} {
					name := fmt.Sprintf("settled %v, lost %v, published %v, since %s", settled, lost, published, since)
					ledger := openDiskLedger(t)
					store, ctx, root := ledger.store, context.Background(), ledger.root
					insertChat(t, store, ctx, "s1", "")
					writeRootFile(t, root, "a.txt", "before\n")
					if lost {
						store.Commands.retention.files = 0
					}
					window := openTestWindow(t, store, ctx, root, "make")
					window.PrepareReceipt()
					writeRootFile(t, root, "a.txt", "after\n")
					deliverWrites(ctx, root, "a.txt")
					if settled {
						testutil.FailErr(t, "settle", store.Commands.settleCommandWindow(ctx, window.window, time.Now()))
					}
					if published {
						insertStoredMessage(t, store, "result", 1, api.MessageRoleTool, api.MessageVisibilityTranscript, "", fmt.Sprintf(
							`{"tool":"command","tool_call_id":"call-1","card_facts":[{"kind":"source_observation","source_windows":[%q]}]}`, window.ID))
					}
					switch since {
					case "the report":
						insertStoredMessage(t, store, "report", 2, api.MessageRoleUser, api.MessageVisibilityInternal, signal("call-1"), "")
					case "an unanswered turn", "an answered turn":
						insertStoredMessage(t, store, "prompt", 2, api.MessageRoleUser, api.MessageVisibilityTranscript, "", "")
					}
					if since == "an answered turn" {
						insertStoredMessage(t, store, "answer", 3, api.MessageRoleAssistant, api.MessageVisibilityTranscript, "", "")
					}

					// A second stop before the delivery loses nothing either.
					for range 2 {
						next := New(ledger.sqlDB, ledger.contentDir, Timing{})
						var got []LateObservation
						next.Commands.SetLateObservation(func(_ context.Context, late LateObservation) { got = append(got, late) })
						testutil.FailErr(t, "recover windows", next.Commands.RecoverInterruptedWindows(ctx))
						testutil.FailErr(t, "report", next.Commands.ReportUnheard(ctx, signal, attachedRoots(root)))

						owed := published && (since == "nothing" || since == "an unanswered turn") && (lost || !settled)
						if !owed {
							if len(got) != 0 {
								t.Fatalf("%s: reported %+v", name, got)
							}
							continue
						}
						if len(got) != 1 || got[0].SessionID != "s1" || got[0].ToolCallID != "call-1" || got[0].CommandLine != "make" || got[0].UnkeptUnread {
							t.Fatalf("%s: reported %+v", name, got)
						}
						if settled && !slices.Equal(got[0].Unkept.Paths, []string{root + "/a.txt"}) {
							t.Fatalf("%s: files %+v", name, got[0].Unkept)
						}
						if interrupted := slices.Equal(got[0].Uncompared, []string{root}); interrupted == settled {
							t.Fatalf("%s: uncompared folders %v", name, got[0].Uncompared)
						}
					}
				}
			}
		}
	}
}

// A chat whose folders cannot be read still owes its agent the report, which
// then says so.
func TestAReportNamesNoFolderItCannotRead(t *testing.T) {
	ledger := openDiskLedger(t)
	store, ctx, root := ledger.store, context.Background(), ledger.root
	insertChat(t, store, ctx, "s1", "")
	window := openTestWindow(t, store, ctx, root, "make")
	insertStoredMessage(t, store, "result", 1, api.MessageRoleTool, api.MessageVisibilityTranscript, "", fmt.Sprintf(
		`{"tool":"command","tool_call_id":"call-1","card_facts":[{"kind":"source_observation","source_windows":[%q]}]}`, window.ID))

	next := New(ledger.sqlDB, ledger.contentDir, Timing{})
	var got []LateObservation
	next.Commands.SetLateObservation(func(_ context.Context, late LateObservation) { got = append(got, late) })
	testutil.FailErr(t, "recover windows", next.Commands.RecoverInterruptedWindows(ctx))
	testutil.FailErr(t, "report", next.Commands.ReportUnheard(ctx, func(id string) string { return id },
		func(context.Context, string) ([]projectroot.RootRef, error) {
			return nil, errors.New("store unavailable")
		}))
	if len(got) != 1 || !got[0].UnkeptUnread || len(got[0].Uncompared) != 0 || len(got[0].Unkept.Paths) != 0 {
		t.Fatalf("reported %+v", got)
	}
}

func attachedRoots(root string) func(context.Context, string) ([]projectroot.RootRef, error) {
	return func(context.Context, string) ([]projectroot.RootRef, error) {
		return rootRefsOf(onDiskRoots(root)), nil
	}
}
