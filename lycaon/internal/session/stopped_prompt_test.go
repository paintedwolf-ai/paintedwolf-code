package session

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// promptStep is how far a prompt had come when the person stopped the chat.
type promptStep string

const (
	stepSent    promptStep = "sent"
	stepWaiting promptStep = "waiting"
	stepTaken   promptStep = "taken"
	stepOpening promptStep = "opening its turn"
	stepOpened  promptStep = "turn opened"
	stepStored  promptStep = "message stored"
)

// stopAtTurn stops the chat when a turn reaches a step.
type stopAtTurn struct {
	store.TurnRepository
	step promptStep
	stop func()
	once sync.Once
	// reached says that a turn came to the step.
	reached atomic.Bool
}

// checkReached fails, after a drain, if no turn came to the step: then nothing
// has asked for the stop.
func (s *stopAtTurn) checkReached(t *testing.T) {
	t.Helper()
	if !s.reached.Load() {
		t.Fatalf("no turn came to %q", s.step)
	}
}

func (s *stopAtTurn) reach(ctx context.Context, step promptStep) {
	if step == s.step {
		s.once.Do(func() {
			s.reached.Store(true)
			go s.stop()
			<-ctx.Done()
		})
	}
}

func (s *stopAtTurn) BeginTurn(ctx context.Context, in store.TurnStart) (store.TurnExecution, error) {
	s.reach(ctx, stepOpening)
	turn, err := s.TurnRepository.BeginTurn(ctx, in)
	s.reach(ctx, stepOpened)
	return turn, err
}

func (s *stopAtTurn) CheckpointTurn(ctx context.Context, turnID, attemptID string, phase store.TurnPhase, checkpoint string) error {
	s.reach(ctx, stepStored)
	return s.TurnRepository.CheckpointTurn(ctx, turnID, attemptID, phase, checkpoint)
}

// signalledClaim reports the first draft taken for a turn.
type signalledClaim struct {
	store.SubmissionRepository
	taken chan struct{}
	once  sync.Once
}

func (s *signalledClaim) ClaimPromptSubmissions(ctx context.Context, ids []string) ([]store.PromptSubmission, bool, error) {
	rows, all, err := s.SubmissionRepository.ClaimPromptSubmissions(ctx, ids)
	s.once.Do(func() { close(s.taken) })
	return rows, all, err
}

// begunStop reports that a stop has closed admission.
type begunStop struct {
	begun chan struct{}
	once  sync.Once
}

func (s *begunStop) FenceWatches(context.Context, []string) error {
	s.once.Do(func() { close(s.begun) })
	return nil
}

func (*begunStop) ReconcileStoppedWatches(context.Context, []string) (int, error) { return 0, nil }

// After a stop, a person's text stands in the chat or in the draft, in exactly
// one of them, however far the prompt had come. One whose turn had not opened is
// a draft again that only the person starts.
func TestAStoppedPromptStandsInTheChatOrInTheDraft(t *testing.T) {
	kinds := []struct {
		name  string
		texts []string
		// request is how many of them are asked first, as one message.
		request int
		// reversed drafts were put in another order before they were linked.
		reversed, pointing bool
	}{
		{name: "one draft", texts: replayTexts[:1], request: 1},
		{name: "linked drafts", texts: replayTexts[:2], request: 2},
		{name: "linked in another order", texts: replayTexts, request: 3, reversed: true},
		{name: "linked command first", texts: []string{"/plan the parser.", replayTexts[0]}, request: 1},
		{name: "linked command in the middle", texts: []string{replayTexts[0], "/plan the parser.", replayTexts[1]}, request: 1},
		{name: "pointing at a file", texts: []string{pointingText}, request: 1, pointing: true},
	}
	for _, kind := range kinds {
		for _, step := range []promptStep{stepSent, stepWaiting, stepTaken, stepOpening, stepOpened, stepStored} {
			t.Run(fmt.Sprintf("%s/%s", kind.name, step), func(t *testing.T) {
				ctx := t.Context()
				repos := storetest.New(t, testdbseed.DefaultProjectID)
				claims := &signalledClaim{SubmissionRepository: repos.Submissions, taken: make(chan struct{})}
				turns := &stopAtTurn{TurnRepository: repos.Turns, step: step}
				repos.Submissions, repos.Turns = claims, turns
				mgr := newTestManagerWithStore(t, repos)
				stopBegun := &begunStop{begun: make(chan struct{})}
				mgr.Stops.SetWatchStop(stopBegun)
				sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create session", err)
				testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())

				stopped := make(chan error, 1)
				stop := func() { stopped <- mgr.Stops.Abort(ctx, sess.ID, "user stopped") }
				turns.stop = stop

				var ids []string
				for _, text := range kind.texts {
					in := promptinput.Input{TurnKind: turnkind.User, Text: text}
					if kind.pointing {
						in.SourceContext = fileContext(t, repos, sess.ID)
					}
					row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, in)
					testutil.FailErr(t, "admit the prompt", err)
					ids = append(ids, row.ID)
					if step != stepSent && !kind.pointing {
						testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, text))
					}
				}
				texts := slices.Clone(kind.texts)
				if len(ids) > 1 && step != stepSent {
					draft := mgr.Chats.Drafts.Snapshot(sess.ID)
					if kind.reversed {
						slices.Reverse(ids)
						slices.Reverse(texts)
						draft, err = mgr.Chats.Drafts.Reorder(ctx, sess.ID, draft.Revision, ids)
						testutil.FailErr(t, "reorder the drafts", err)
					}
					_, err = mgr.Chats.Drafts.Link(ctx, sess.ID, draft.Revision, ids)
					testutil.FailErr(t, "link the drafts", err)
				}

				drained := make(chan struct{})
				drain := func() {
					defer close(drained)
					mgr.Submissions.DrainQueue(ctx, sess.ID)
				}
				switch step {
				case stepSent, stepWaiting:
					close(drained)
					go stop()
				case stepTaken:
					// The lock keeps the prompt between its claim and its turn.
					lock := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
					lock.Lock()
					go drain()
					if !kind.pointing {
						<-claims.taken
					}
					go stop()
					<-stopBegun.begun
					lock.Unlock()
				default:
					drain()
					turns.checkReached(t)
				}
				testutil.FailErr(t, "stop", <-stopped)
				<-drained

				checkEachTextStandsOnce(t, "after the stop", mgr, repos, sess.ID, kind.texts)
				opened := step == stepOpened || step == stepStored
				draft := mgr.Chats.Drafts.Snapshot(sess.ID)
				if returned := (step == stepTaken || step == stepOpening) && !kind.pointing; draft.Hold != returned {
					t.Errorf("after the stop the draft is %+v, want it held: %v", draft, returned)
				}
				stands := userTexts(t, repos, sess.ID)
				for _, item := range draft.QueueItems {
					stands = append(stands, item.Text)
				}
				if got, want := strings.Join(stands, "\n\n"), strings.Join(texts, "\n\n"); got != want {
					t.Errorf("after the stop the prompts stand as %q, want %q", got, want)
				}
				wantStatus := store.PromptSubmissionQueued
				switch {
				case opened:
					wantStatus = store.PromptSubmissionInterrupted
				case kind.pointing:
					wantStatus = store.PromptSubmissionCanceled
				}
				for _, id := range ids[:kind.request] {
					row, err := repos.Submissions.GetPromptSubmission(ctx, id)
					testutil.FailErr(t, "read the receipt", err)
					if row.Status != wantStatus {
						t.Errorf("after the stop a prompt is %s, want %s", row.Status, wantStatus)
					}
				}

				// The next waiting draft starts after a stop, a returned one does not.
				chat := userTexts(t, repos, sess.ID)
				mgr.Submissions.DrainQueue(ctx, sess.ID)
				checkEachTextStandsOnce(t, "after the next drain", mgr, repos, sess.ID, kind.texts)
				if (draft.Hold || opened && kind.request == len(ids)) && !slices.Equal(userTexts(t, repos, sess.ID), chat) {
					t.Errorf("a stopped prompt started again: %q", userTexts(t, repos, sess.ID))
				}

				after := newTestManagerWithStore(t, repos)
				_, err = after.Submissions.RecoverPromptSubmissions(ctx)
				testutil.FailErr(t, "recover the prompts", err)
				testutil.FailErr(t, "drain after a restart", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))
				checkEachTextStandsOnce(t, "after a restart", after, repos, sess.ID, kind.texts)
			})
		}
	}
}
