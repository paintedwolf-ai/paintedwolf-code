package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/stopping"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/slash"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/pkg/api"
)

// crash is where the host died: linked prompts had opened the interrupted turn,
// sent ones had followed inside it, and the rest were still drafts.
type crash struct {
	linked, sent int
	// reversed linked prompts had been put in another order than they were sent.
	reversed bool
	// claimed drafts had been taken for a turn that had not opened.
	claimed int
	// stored reports whether the opening message was written.
	stored bool
	// end is how the turn had ended, empty while it was open, and closed how
	// many of its linked prompts had been closed by then.
	end    store.TurnStatus
	closed int
}

func everyCrash(prompts int) []crash {
	var crashes []crash
	for linked := range prompts + 1 {
		for sent := range prompts - linked + 1 {
			crashes = append(crashes, crash{linked: linked, sent: sent, stored: true})
		}
		if linked == 0 {
			continue
		}
		crashes = append(crashes, crash{linked: linked}, crash{claimed: linked})
		if linked > 1 {
			crashes = append(crashes, crash{linked: linked, reversed: true}, crash{linked: linked, reversed: true, stored: true})
		}
		for _, end := range store.AllTurnStatusValues() {
			if end.IsUnpublished() {
				continue
			}
			for closed := range linked + 1 {
				crashes = append(crashes, crash{linked: linked, stored: true, end: end, closed: closed})
			}
		}
	}
	return crashes
}

type restarted struct {
	*Host
	repos   *store.Repositories
	session string
	workers *queueRoundWorkerQueue
	turns   *stopAtTurn
	// ids are the prompts in order: the asked ones, the drafts, and one that
	// points at a file and so is never a draft.
	ids   []string
	asked int
	// want is what the asked prompts say in the transcript.
	want []string
}

// restart boots a host on what a crash left, with a worker still running. It
// can no longer read the stored input of the unreadable prompts.
func (c crash) restart(t *testing.T, texts []string, unreadable ...int) *restarted {
	t.Helper()
	ctx := t.Context()
	before, repos := newTestManager(t)
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	dir := t.TempDir()
	testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, dir)
	after := &restarted{repos: repos, session: sess.ID, asked: c.linked + c.sent}
	var inputs []promptinput.Input
	for i, text := range append(slices.Clone(texts), pointingText) {
		in := promptinput.Input{TurnKind: turnkind.User, Text: text}
		if i == len(texts) {
			in.SourceContext = fileContext(t, repos, sess.ID)
		}
		row, _, err := before.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, in)
		testutil.FailErr(t, "admit the prompt", err)
		in.SubmissionID = row.ID
		after.ids, inputs = append(after.ids, row.ID), append(inputs, in)
	}
	if c.claimed > 0 {
		_, _, err = repos.Submissions.ClaimPromptSubmissions(ctx, after.ids[:c.claimed])
		testutil.FailErr(t, "claim the drafts", err)
	}
	if c.linked > 0 {
		order, linked := slices.Clone(after.ids[:c.linked]), slices.Clone(inputs[:c.linked])
		if c.reversed {
			slices.Reverse(order)
			slices.Reverse(linked)
		}
		claims, _, err := repos.Submissions.ClaimPromptSubmissions(ctx, order)
		testutil.FailErr(t, "claim the opening prompts", err)
		opening := promptinput.Coalesce(linked)
		turn, err := before.Runner.Turns.Begin(ctx, sess, opening)
		testutil.FailErr(t, "begin the turn", err)
		if c.stored {
			_, err = before.Runner.Instructions.Apply(ctx, sess.ID, opening)
			testutil.FailErr(t, "store the opening message", err)
		}
		if !c.stored {
			opening = promptinput.Coalesce(slices.DeleteFunc(linked, func(in promptinput.Input) bool {
				return slices.Contains(unreadable, slices.Index(after.ids, in.SubmissionID))
			}))
		}
		if opening.Text != "" {
			after.want = append(after.want, opening.Text)
		}
		if c.end != "" {
			testutil.FailErr(t, "end the turn", repos.Turns.SettleTurn(ctx, turn.Turn.ID, turn.Attempt.ID, c.end, "", "", ""))
			for _, claim := range claims[:c.closed] {
				testutil.FailErr(t, "close a prompt", repos.Submissions.FinishPromptSubmission(ctx, claim.ID, claim.ClaimToken,
					store.PromptSubmissionStatus(c.end), "", store.PromptSubmissionFailure{}))
			}
		}
	}
	for _, in := range inputs[c.linked:after.asked] {
		in.Continuation = true
		_, err = before.Runner.Instructions.Apply(ctx, sess.ID, in)
		testutil.FailErr(t, "store a prompt sent into the turn", err)
		after.want = append(after.want, in.Text)
	}

	for _, i := range unreadable {
		_, err = repos.DB().ExecContext(ctx, `UPDATE prompt_submissions SET input_json = ? WHERE id = ?`, store.RecoveryReentryJSON, after.ids[i])
		testutil.FailErr(t, "make the input unreadable", err)
	}
	_, err = repos.Turns.RecoverTurns(ctx)
	testutil.FailErr(t, "recover the turn", err)
	after.turns = &stopAtTurn{TurnRepository: repos.Turns}
	repos.Turns = after.turns
	after.Host = newTestManagerWithStore(t, repos)
	after.workers = &queueRoundWorkerQueue{jobs: []api.WorkerTask{{
		ID: "job", ParentSessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: dir, Status: api.WorkerStatusRunning,
	}}}
	after.SetWorkerQueue(after.workers, nil)
	recovered, err := after.Submissions.RecoverPromptSubmissions(ctx)
	testutil.FailErr(t, "recover the prompts", err)
	waiting := after.ids
	if c.end != "" {
		waiting = after.ids[c.linked:]
	}
	if !slices.Equal(recovered, waiting) {
		t.Fatalf("recovered %v, want the prompts whose turn had not ended %v", recovered, waiting)
	}
	testutil.FailErr(t, "drain while a worker runs", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))
	return after
}

func (r *restarted) receipts(t *testing.T) []store.PromptSubmissionStatus {
	t.Helper()
	var statuses []store.PromptSubmissionStatus
	for _, id := range r.ids {
		row, err := r.repos.Submissions.GetPromptSubmission(t.Context(), id)
		testutil.FailErr(t, "read the receipt", err)
		statuses = append(statuses, row.Status)
	}
	return statuses
}

var replayTexts = []string{"Read main.go.", "Then go.mod.", "Then the tests."}

const pointingText = "Look at this file."

// fileContext points at a file of the session's workspace.
func fileContext(t *testing.T, repos *store.Repositories, session string) *api.SourceContext {
	t.Helper()
	target := api.NavigationTarget{ProjectID: testdbseed.DefaultProjectID, Path: "main.go", EntryKind: api.NavigationEntryKindFile}
	testutil.FailErr(t, "read the workspace root", repos.DB().QueryRowContext(t.Context(),
		`SELECT workspace_root_id FROM sessions WHERE id = ?`, session).Scan(&target.RootID))
	return &api.SourceContext{Locations: []api.NavigationTarget{target}}
}

// drafts are the prompts that a person can still change.
func (r *restarted) drafts() []string { return r.ids[r.asked : len(r.ids)-1] }

// wantReceipts lists each prompt's status: how an ended turn left its own, and
// for the others the given one.
func (c crash) wantReceipts(r *restarted, asked, draft, pointing store.PromptSubmissionStatus) []store.PromptSubmissionStatus {
	want := make([]store.PromptSubmissionStatus, len(r.ids))
	for i := range want {
		switch {
		case i < c.linked && c.end != "":
			want[i] = store.PromptSubmissionStatus(c.end)
		case i < r.asked:
			want[i] = asked
		case i < len(want)-1:
			want[i] = draft
		default:
			want[i] = pointing
		}
	}
	return want
}

// After a restart each prompt is a draft or was already asked, never both: a
// change made to a draft always counts, and what was asked is asked once, as sent.
func TestARecoveredPromptIsEitherADraftOrAlreadyAsked(t *testing.T) {
	for _, crash := range everyCrash(len(replayTexts)) {
		t.Run(fmt.Sprintf("%+v", crash), func(t *testing.T) {
			ctx := t.Context()
			after := crash.restart(t, replayTexts)
			want := after.want
			draft := after.Chats.Drafts.Snapshot(after.session)
			var drafts []string
			for _, item := range draft.QueueItems {
				drafts = append(drafts, item.ID)
				changed := "Changed: " + item.Text
				want = append(want, changed)
				var err error
				draft, err = after.Chats.Drafts.UpdateText(ctx, after.session, draft.Revision, item.ID, changed)
				testutil.FailErr(t, "change the draft", err)
			}
			if !slices.Equal(drafts, after.drafts()) {
				t.Errorf("drafts = %v, want the prompts not asked yet %v", drafts, after.drafts())
			}
			want = append(want, pointingText)

			after.workers.jobs = nil
			testutil.FailErr(t, "drain after the worker", after.Submissions.DrainPromptSubmissions(ctx, after.session))
			if got := userTexts(t, after.repos, after.session); !slices.Equal(got, want) {
				t.Errorf("prompts asked = %q, want %q", got, want)
			}
			done := store.PromptSubmissionComplete
			if got, want := after.receipts(t), crash.wantReceipts(after, done, done, done); !slices.Equal(got, want) {
				t.Errorf("the prompts ended %v, want %v", got, want)
			}
		})
	}
}

// userTexts are the prompts of a session's transcript.
func userTexts(t *testing.T, repos *store.Repositories, session string) []string {
	t.Helper()
	messages, err := repos.Transcript.GetMessages(t.Context(), session)
	testutil.FailErr(t, "read the messages", err)
	var texts []string
	for _, message := range messages {
		if api.IsUserInstructionMessage(message) {
			texts = append(texts, message.Content)
		}
	}
	return texts
}

// checkEachTextStandsOnce fails unless every text stands in the chat or in the
// draft, and only once.
func checkEachTextStandsOnce(t *testing.T, when string, mgr *Host, repos *store.Repositories, session string, texts []string) {
	t.Helper()
	chat, draft := userTexts(t, repos, session), []string(nil)
	for _, item := range mgr.Chats.Drafts.Snapshot(session).QueueItems {
		draft = append(draft, item.Text)
	}
	for _, text := range texts {
		if n := strings.Count(strings.Join(slices.Concat(chat, draft), "\n"), text); n != 1 {
			t.Errorf("%s, %q stands %d times, want once: chat %q, draft %q", when, text, n, chat, draft)
		}
		if _, command := slash.ParseCommand(text); command && slices.ContainsFunc(chat, func(message string) bool {
			return message != text && strings.Contains(message, text)
		}) {
			t.Errorf("%s, the command %q was asked together with another prompt: %q", when, text, chat)
		}
	}
}

// A stop leaves nothing running that the person cannot see and remove: only
// drafts outlive it, and no text is lost without the chat saying so.
func TestAStopTakesBackEveryPromptThatIsNotADraft(t *testing.T) {
	stock, err := usernotice.LoadNoticeDir(filepath.Join(testpath.ModuleRoot(), "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load the notices", err)
	notices := usernotice.NewCatalog(stock)
	texts := append(slices.Clone(replayTexts), pointingText)
	for _, unreadable := range [][]int{nil, {0}, {1}, {2}, {3}, {0, 1, 2, 3}} {
		for _, crash := range everyCrash(len(replayTexts)) {
			t.Run(fmt.Sprintf("%+v/unreadable=%v", crash, unreadable), func(t *testing.T) {
				after := crash.restart(t, replayTexts, unreadable...)
				after.workers.jobs = nil
				testutil.FailErr(t, "bind the notices", after.Stops.SetNotices(notices))
				testutil.FailErr(t, "stop", after.Stops.Abort(t.Context(), after.session, "user stopped"))

				taken := store.PromptSubmissionCanceled
				receipts := crash.wantReceipts(after, taken, store.PromptSubmissionQueued, taken)
				var standing []string
				// Prompts sent as one message are missing as one message.
				missing := map[int]bool{}
				for i, text := range texts {
					inMessage := i < crash.linked
					if !slices.Contains(unreadable, i) || i < after.asked && (!inMessage || crash.stored) {
						standing = append(standing, text)
						continue
					}
					if receipts[i] = taken; inMessage {
						i = 0
					}
					missing[i] = true
				}
				if got := after.receipts(t); !slices.Equal(got, receipts) {
					t.Errorf("after the stop the prompts are %v, want %v", got, receipts)
				}
				after.checkSettled(t, "after the stop", after.Host, standing)
				if after.Chats.Drafts.Snapshot(after.session).Hold {
					t.Error("the queue waits although the stop took no prompt back into it")
				}
				messages, err := after.repos.Transcript.GetMessages(t.Context(), after.session)
				testutil.FailErr(t, "read the messages", err)
				said := 0
				for _, message := range messages {
					if message.HostSignalID != stopping.PromptNotRestoredCode {
						continue
					}
					said++
					if message.Content == "" || message.Visibility != api.MessageVisibilityTranscript || api.IsUserInstructionMessage(message) {
						t.Errorf("the person does not see the notice as the host's: %+v", message)
					}
				}
				if said != len(missing) {
					t.Errorf("the chat has %d notices, want one for each of %d missing messages", said, len(missing))
				}
			})
		}
	}
}

// checkSettled fails unless each text stands once, what was asked stands as it
// was sent, and no interrupted turn still waits to run.
func (r *restarted) checkSettled(t *testing.T, when string, mgr *Host, texts []string) {
	t.Helper()
	checkEachTextStandsOnce(t, when, mgr, r.repos, r.session, texts)
	chat := userTexts(t, r.repos, r.session)
	for _, asked := range r.want {
		if !slices.Contains(chat, asked) {
			t.Errorf("%s, the chat lacks %q as it was sent: %q", when, asked, chat)
		}
	}
	var open int
	testutil.FailErr(t, "count the turns still to run", r.repos.DB().QueryRowContext(t.Context(),
		`SELECT count(*) FROM turns WHERE session_id = ? AND status = 'recovering'`, r.session).Scan(&open))
	if open != 0 {
		t.Errorf("%s, %d turns still wait to run", when, open)
	}
}

// A stop can meet the prompts as they start again after a crash. Each text stands
// once then, and through a second stop, another prompt and another restart.
func TestAStopDuringTheSecondRunLeavesEachTextOnce(t *testing.T) {
	const later = "One more thing."
	for _, crash := range everyCrash(len(replayTexts)) {
		for _, step := range []promptStep{stepOpening, stepOpened, stepStored} {
			t.Run(fmt.Sprintf("%+v/%s", crash, step), func(t *testing.T) {
				ctx := t.Context()
				after := crash.restart(t, replayTexts)
				after.workers.jobs = nil
				texts := append(slices.Clone(replayTexts), pointingText)
				stopped := make(chan error, 1)
				after.turns.step, after.turns.stop = step, func() { stopped <- after.Stops.Abort(ctx, after.session, "user stopped") }
				after.Submissions.DrainQueue(ctx, after.session)
				after.turns.checkReached(t)
				testutil.FailErr(t, "stop", <-stopped)
				after.checkSettled(t, "after the stop", after.Host, texts)
				testutil.FailErr(t, "stop again", after.Stops.Abort(ctx, after.session, "user stopped"))
				after.checkSettled(t, "after a second stop", after.Host, texts)

				row, _, err := after.Submissions.AdmitPrompt(ctx, after.session, uuid.NewString(), later, promptinput.Input{TurnKind: turnkind.User, Text: later})
				testutil.FailErr(t, "admit another prompt", err)
				testutil.FailErr(t, "place it", after.Submissions.RouteDraft(ctx, row, later))
				chat, held := userTexts(t, after.repos, after.session), after.Chats.Drafts.Snapshot(after.session).Hold
				after.Submissions.DrainQueue(ctx, after.session)
				if now := userTexts(t, after.repos, after.session); held && !slices.Equal(now, chat) {
					t.Errorf("another prompt started the held ones: %q, before %q", now, chat)
				}
				texts = append(texts, later)
				after.checkSettled(t, "after another prompt", after.Host, texts)

				_, err = after.repos.Turns.RecoverTurns(ctx)
				testutil.FailErr(t, "recover the turns", err)
				again := newTestManagerWithStore(t, after.repos)
				_, err = again.Submissions.RecoverPromptSubmissions(ctx)
				testutil.FailErr(t, "recover the prompts", err)
				testutil.FailErr(t, "drain after another restart", again.Submissions.DrainPromptSubmissions(ctx, after.session))
				after.checkSettled(t, "after another restart", again, texts)
			})
		}
	}
}

// heldClaim stops the first claim after it is stored until release closes.
type heldClaim struct {
	store.SubmissionRepository
	taken, release chan struct{}
	once           sync.Once
}

func (h *heldClaim) ClaimPromptSubmission(ctx context.Context, id string) (*store.PromptSubmission, bool, error) {
	row, claimed, err := h.SubmissionRepository.ClaimPromptSubmission(ctx, id)
	h.once.Do(func() {
		close(h.taken)
		<-h.release
	})
	return row, claimed, err
}

// The sender of a prompt and the dispatcher of a turn that is ending can both
// pick it up. Whichever is first, a prompt that is run is not a draft as well.
func TestAPromptTakenForATurnIsNotADraftAsWell(t *testing.T) {
	for _, draftFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("draftFirst=%v", draftFirst), func(t *testing.T) {
			ctx := t.Context()
			repos := storetest.New(t, testdbseed.DefaultProjectID)
			held := &heldClaim{SubmissionRepository: repos.Submissions, taken: make(chan struct{}), release: make(chan struct{})}
			repos.Submissions = held
			mgr := newTestManagerWithStore(t, repos)
			sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "prompt", promptinput.Input{TurnKind: turnkind.User, Text: "Read main.go."})
			testutil.FailErr(t, "admit the prompt", err)
			if draftFirst {
				testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, "Read main.go."))
			}

			ran, placed := make(chan error, 1), make(chan error, 1)
			go func() {
				lock := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
				lock.Lock()
				_, err := mgr.Submissions.RunClaimedLocked(ctx, row.ID, lock)
				ran <- err
			}()
			<-held.taken
			go func() { placed <- mgr.Submissions.RouteDraft(ctx, row, "Read main.go.") }()
			close(held.release)
			testutil.FailErr(t, "run the prompt", <-ran)
			testutil.FailErr(t, "send the prompt", <-placed)
			if items := mgr.Chats.Drafts.Snapshot(sess.ID).QueueItems; len(items) != 0 {
				t.Errorf("a prompt that was run is still a draft: %+v", items)
			}
		})
	}
}

type refusedSettlement struct {
	store.SubmissionRepository
	err error
}

func (s *refusedSettlement) SettleSentPromptsTx(ctx context.Context, tx *sql.Tx, ids []string) error {
	return errors.Join(s.SubmissionRepository.SettleSentPromptsTx(ctx, tx, ids), s.err)
}

// Prompts sent into a running turn are stored and settled in one write, so a
// crash leaves them either waiting or asked.
func TestASentPromptIsStoredTogetherWithItsReceipts(t *testing.T) {
	for linked := range 3 {
		t.Run(fmt.Sprint(linked+1), func(t *testing.T) {
			ctx := t.Context()
			repos := storetest.New(t, testdbseed.DefaultProjectID)
			settlement := &refusedSettlement{SubmissionRepository: repos.Submissions, err: errors.New("the write stops here")}
			repos.Submissions = settlement
			mgr := newTestManagerWithStore(t, repos)
			sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "mark session busy", repos.Sessions.UpdateSession(ctx, sess.ID, func(current *api.Session) {
				current.Status = api.SessionStatusBusy
			}))
			var ids, texts []string
			for i := range linked + 1 {
				text := fmt.Sprintf("Prompt %d.", i+1)
				row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, promptinput.Input{TurnKind: turnkind.User, Text: text})
				testutil.FailErr(t, "admit the prompt", err)
				testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, text))
				ids, texts = append(ids, row.ID), append(texts, text)
			}
			draft := mgr.Chats.Drafts.Snapshot(sess.ID)
			if linked > 0 {
				draft, err = mgr.Chats.Drafts.Link(ctx, sess.ID, draft.Revision, ids)
				testutil.FailErr(t, "link the drafts", err)
			}
			_, err = mgr.Chats.Drafts.Send(ctx, sess.ID, draft.Revision)
			testutil.FailErr(t, "send the drafts", err)

			check := func(messages []string, status store.PromptSubmissionStatus) {
				t.Helper()
				stored, err := repos.Transcript.GetMessages(ctx, sess.ID)
				testutil.FailErr(t, "read the messages", err)
				var got []string
				for _, message := range stored {
					got = append(got, message.Content)
				}
				if !slices.Equal(got, messages) {
					t.Errorf("messages = %q, want %q", got, messages)
				}
				for i, id := range ids {
					row, err := repos.Submissions.GetPromptSubmission(ctx, id)
					testutil.FailErr(t, "read the receipt", err)
					if row.Status != status {
						t.Errorf("receipt %d is %s, want %s", i, row.Status, status)
					}
				}
			}
			if _, err := mgr.Submissions.TakeSend(ctx, sess.ID); !errors.Is(err, settlement.err) {
				t.Fatalf("send with a stopped write = %v", err)
			}
			check(nil, store.PromptSubmissionQueued)
			settlement.err = nil
			_, err = mgr.Submissions.TakeSend(ctx, sess.ID)
			testutil.FailErr(t, "send again", err)
			check([]string{strings.Join(texts, "\n\n")}, store.PromptSubmissionComplete)
		})
	}
}
