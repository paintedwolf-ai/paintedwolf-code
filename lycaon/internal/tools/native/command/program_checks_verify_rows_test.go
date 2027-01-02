package command_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestVerifyRowObjectiveMatrix exercises every plan-row state crossed with
// coordinator and worker actors for both piped (`CMD | verify pN`) and
// standalone (`verify pN`) forms.
func TestVerifyRowObjectiveMatrix(t *testing.T) {
	const (
		cmd         = "printf ok"
		turnCurrent = "intent-current"
		turnEarlier = "intent-earlier"
	)
	type planState struct {
		name           string
		setup          func(t *testing.T, f *checkFixture, ledger *sourceledger.Store) (targetRow string)
		coordPipedOK   bool // true when `CMD | verify pN` succeeds (either bound or plain `| verify`)
		coordPipedBind bool // true when `CMD | verify pN` binds to the row objective
		coordStandOK   bool // true when standalone `verify pN` runs the declared checker
		coordReason    string
	}

	makeSpec := func(t *testing.T, f *checkFixture, ledger *sourceledger.Store) *progress.ObjectiveSpec {
		t.Helper()
		revision, root := sourceledger.VerificationState(t.Context(), ledger.Inventory, f.Dir)
		return &progress.ObjectiveSpec{
			Artifact:  progress.VerificationArtifact{Kind: "source_tree", Identity: root, Version: revision},
			Predicate: progress.VerificationPredicate{Kind: "exit_status", Checker: cmd, Selector: "all", Expected: "0"},
		}
	}

	states := []planState{
		{
			name: "no_plan",
			setup: func(t *testing.T, f *checkFixture, _ *sourceledger.Store) string {
				return "p1"
			},
			coordReason: "no_such_row",
		},
		{
			name: "rows_without_check",
			setup: func(t *testing.T, f *checkFixture, _ *sourceledger.Store) string {
				added, err := f.ProgressStore().Apply(t.Context(), f.Session, progresstest.Edit{
					Add: []progresstest.Item{{Label: "Deliver the change"}, {Label: "Update docs"}},
				}, progresstest.Turn{ID: turnCurrent})
				testutil.FailErr(t, "add label-only rows", err)
				return added.AddedItemIDs[0]
			},
			coordPipedOK: true,
			coordReason:  "no_check",
		},
		{
			name: "row_with_check",
			setup: func(t *testing.T, f *checkFixture, ledger *sourceledger.Store) string {
				added, err := f.ProgressStore().Apply(t.Context(), f.Session, progresstest.Edit{
					Add: []progresstest.Item{{Label: "Checked item", Objective: makeSpec(t, f, ledger)}},
				}, progresstest.Turn{ID: turnCurrent})
				testutil.FailErr(t, "add checked row", err)
				return added.AddedItemIDs[0]
			},
			coordPipedOK:   true,
			coordPipedBind: true,
			coordStandOK:   true,
		},
		{
			name: "several_rows_with_checks",
			setup: func(t *testing.T, f *checkFixture, ledger *sourceledger.Store) string {
				added, err := f.ProgressStore().Apply(t.Context(), f.Session, progresstest.Edit{
					Add: []progresstest.Item{
						{Label: "First unchecked"},
						{Label: "Second checked", Objective: makeSpec(t, f, ledger)},
						{Label: "Third checked", Objective: makeSpec(t, f, ledger)},
					},
				}, progresstest.Turn{ID: turnCurrent})
				testutil.FailErr(t, "add several rows", err)
				return added.AddedItemIDs[1] // p2
			},
			coordPipedOK:   true,
			coordPipedBind: true,
			coordStandOK:   true,
		},
		{
			name: "earlier_request_check",
			setup: func(t *testing.T, f *checkFixture, ledger *sourceledger.Store) string {
				added, err := f.ProgressStore().Apply(t.Context(), f.Session, progresstest.Edit{
					Add: []progresstest.Item{{Label: "Earlier checked", Objective: makeSpec(t, f, ledger)}},
				}, progresstest.Turn{ID: turnEarlier})
				testutil.FailErr(t, "add earlier checked row", err)
				return added.AddedItemIDs[0]
			},
			coordReason: "earlier_request",
		},
	}

	actors := []struct {
		name     string
		isWorker bool
	}{
		{name: "coordinator", isWorker: false},
		{name: "worker", isWorker: true},
	}

	for _, st := range states {
		for _, actor := range actors {
			t.Run(st.name+"/"+actor.name, func(t *testing.T) {
				for _, form := range []struct {
					name  string
					piped bool
				}{
					{name: "piped", piped: true},
					{name: "standalone", piped: false},
				} {
					t.Run(form.name, func(t *testing.T) {
						f := newCheckFixture(t, "")
						ledger := f.AttachLedger(t, sourceledger.Timing{})
						testutil.FailErr(t, "store turns", store.NewSQL(f.Database).Transcript.AppendMessages(t.Context(), f.Session,
							api.Message{ID: turnEarlier, Role: api.MessageRoleUser, Content: "Earlier request"},
							api.Message{ID: turnCurrent, Role: api.MessageRoleUser, Content: "Current request"},
							api.Message{ID: "assistant", Role: api.MessageRoleAssistant, Content: "Running check"}))
						targetRow := st.setup(t, f, ledger)
						f.Runtime.ProgressStore = f.ProgressStore()
						baseConfigure := f.Configure
						f.Configure = func(tc *tools.ToolContext) {
							baseConfigure(tc)
							tc.Identity.RootSessionID = f.Session
							if actor.isWorker {
								tc.Identity.SessionID = "worker-child-1"
							} else {
								tc.Identity.SessionID = f.Session
							}
							tc.Turn.UserIntentID = turnCurrent
							_, err := f.Database.ExecContext(t.Context(), "UPDATE invocation_receipts SET assistant_message_id='assistant' WHERE id=?", tc.Invocation.ID)
							testutil.FailErr(t, "attach call", err)
						}

						source := "verify " + targetRow
						if form.piped {
							source = cmd + " | verify " + targetRow
						}

						wantOK := false
						if !actor.isWorker {
							if form.piped {
								wantOK = st.coordPipedOK
							} else {
								wantOK = st.coordStandOK
							}
						}

						if wantOK {
							result := f.check(t, source)
							if result.Outcome != api.SourceVerdictPassed {
								t.Fatalf("%s: outcome = %q, want passed", source, result.Outcome)
							}
							if f.out.SourceRun == nil || !f.out.SourceRun.IsCheck {
								t.Fatalf("%s: SourceRun = %+v, want IsCheck=true", source, f.out.SourceRun)
							}
							if st.coordPipedBind {
								if result.Verification == nil || result.Verification.ObjectiveID != targetRow {
									t.Fatalf("%s: verification = %+v, want ObjectiveID=%s", source, result.Verification, targetRow)
								}
							} else {
								// Piped on a row without a check counts as plain `| verify` and notes the row.
								if result.Verification == nil || result.Verification.ObjectiveID != "" {
									t.Fatalf("%s: verification = %+v, want plain | verify (empty ObjectiveID)", source, result.Verification)
								}
							}
							return
						}

						_, err := f.Call(t, t.Context(), source)
						reject := toolrejection.AsToolReject(err)
						if reject == nil {
							t.Fatalf("%s: expected rejection, got err=%v", source, err)
						}
						if reject.Code == policycode.ToolArgsInvalid {
							t.Fatalf("%s: got generic TOOL_ARGS_INVALID (%+v), want dedicated verify-row refusal", source, reject.Data)
						}
						wantReason := st.coordReason
						if actor.isWorker {
							wantReason = "other_session"
						}
						if gotReason, _ := reject.Data["reason"].(string); gotReason != wantReason {
							t.Errorf("%s: reason = %q, want %q (data=%+v)", source, gotReason, wantReason, reject.Data)
						}
						if gotRow, _ := reject.Data["check_row"].(string); gotRow != targetRow {
							t.Errorf("%s: check_row = %q, want %q (data=%+v)", source, gotRow, targetRow, reject.Data)
						}
						if form.piped {
							if gotCmd, _ := reject.Data["checked_command"].(string); gotCmd != cmd {
								t.Errorf("%s: checked_command = %q, want %q (data=%+v)", source, gotCmd, cmd, reject.Data)
							}
						}
					})
				}
			})
		}
	}
}
