package promotionstate_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	lookedChat = "chat"
	lookedFile = "shared.txt"
)

// looker counts looks. With hold, each one lasts until it is let go or ended.
type looker struct {
	looks   atomic.Int32
	started chan struct{}
	hold    chan struct{}
	ended   chan struct{}
}

func (l *looker) Judge(ctx context.Context, _ promotionstate.Open, jobIDs []string) (map[string]overlayplan.Judged, error) {
	l.looks.Add(1)
	if l.hold != nil {
		l.started <- struct{}{}
		select {
		case <-l.hold:
		case <-ctx.Done():
			l.ended <- struct{}{}
			return nil, ctx.Err()
		}
	}
	out := map[string]overlayplan.Judged{}
	for _, id := range jobIDs {
		out[id] = overlayplan.Judged{Judgement: overlayplan.Judgement{Order: api.WorkerPromoteOrderIndependent, CleanPaths: []string{lookedFile}}}
	}
	return out, nil
}

func (*looker) Compose(context.Context, promotionstate.Open, []string) (promotionstate.Composed, error) {
	return promotionstate.Composed{}, errors.New("nothing is composed here")
}

func (*looker) Reviewed(string) string { return "" }

// inBubble runs a test that fails at once when a look never ends.
func inBubble(t *testing.T, run func(t *testing.T)) {
	t.Helper()
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		// The clock starts in 2000, and only a file older than now is settled.
		time.Sleep(time.Until(now) + time.Hour)
		run(t)
	})
}

// looked is a chat with one stored result that changes a file of the project.
func looked(t *testing.T, l *looker) (service *promotionstate.Service, open promotionstate.Open, file string) {
	t.Helper()
	l.started, l.ended = make(chan struct{}, 4), make(chan struct{}, 4)
	root := t.TempDir()
	file = filepath.Join(root, lookedFile)
	testutil.FailErr(t, "write project file", os.WriteFile(file, []byte("before\n"), 0o600))
	settle(t, file)
	settle(t, root)
	service = promotionstate.New()
	t.Cleanup(service.Close)
	service.SetLanding(l)
	open = promotionstate.Open{
		SessionID: lookedChat,
		Tasks:     []api.WorkerTask{{ID: "job", ParentSessionID: lookedChat, ProjectID: "project", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending}},
		Results:   map[string]overlayplan.Result{"job": {WorkerID: "worker", Handle: "result"}},
		Roots:     map[string][]projectroot.RootRef{"job": {{ID: "root", Path: root, IsPrimary: true}}},
		Stored:    map[string][]overlayplan.Path{"job": {{RootID: "root", Rel: lookedFile}}},
		Lineage: resultlineage.New([]resultlineage.Result{{JobID: "job", WorkerID: "worker", CheckpointID: "stored", Status: api.WorkerMergeStatusPending}},
			func(string) (resultlineage.Checkpoint, error) { return resultlineage.Checkpoint{}, nil }),
	}
	return service, open, file
}

// settle returns once a later change to a path shows.
func settle(t *testing.T, path string) {
	t.Helper()
	for {
		info, err := os.Lstat(path)
		testutil.FailErr(t, "observe "+path, err)
		if observed := fspath.ObserveFile(info); !observed.Known {
			t.Fatalf("this system does not identify %s", path)
		} else if observed.SettledBy(time.Now()) {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// Readers share one look for as long as nothing changed. A file put in the place of
// another is a change, also when it has the size and the time of the first.
func TestAnAnswerHoldsUntilAFileIsReplaced(t *testing.T) {
	l := &looker{}
	service, open, file := looked(t, l)
	read := func(want int32) {
		t.Helper()
		plan, err := service.Plan(t.Context(), open)
		testutil.FailErr(t, "plan", err)
		if len(plan.Entries) != 1 || plan.Entries[0].Merge != api.WorkerMergeOutlookJudged || l.looks.Load() != want {
			t.Fatalf("after %d looks the plan is %+v, want %d looks", l.looks.Load(), plan, want)
		}
	}
	read(1)
	read(1)
	was, err := os.Lstat(file)
	testutil.FailErr(t, "observe the file", err)
	next := filepath.Join(t.TempDir(), "next")
	testutil.FailErr(t, "write another", os.WriteFile(next, []byte("behind\n"), was.Mode()))
	testutil.FailErr(t, "give it the same time", os.Chtimes(next, was.ModTime(), was.ModTime()))
	testutil.FailErr(t, "replace the file", os.Rename(next, file))
	now, err := os.Lstat(file)
	testutil.FailErr(t, "observe the other", err)
	if now.Size() != was.Size() || !now.ModTime().Equal(was.ModTime()) {
		t.Fatalf("the replacement differs: %v and %v", now, was)
	}
	settle(t, file)
	settle(t, filepath.Dir(file))
	read(2)
	read(2)
}

// Who asks while a look runs waits for that one. It ends with the last of them.
func TestALookEndsWithTheLastWhoWaitsForIt(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		l := &looker{hold: make(chan struct{})}
		service, open, _ := looked(t, l)
		ask := func() (stop context.CancelFunc, answered chan error) {
			ctx, cancel := context.WithCancel(t.Context())
			answered = make(chan error, 1)
			go func() {
				_, err := service.Plan(ctx, open)
				answered <- err
			}()
			return cancel, answered
		}
		stopFirst, first := ask()
		<-l.started
		stopSecond, second := ask()
		synctest.Wait()
		stopFirst()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatalf("the first got %v", err)
		}
		stopSecond()
		if err := <-second; !errors.Is(err, context.Canceled) {
			t.Fatalf("the second got %v", err)
		}
		<-l.ended
		if looks := l.looks.Load(); looks != 1 {
			t.Fatalf("two who asked at once took %d looks", looks)
		}

		stopThird, third := ask()
		defer stopThird()
		<-l.started
		l.hold <- struct{}{}
		testutil.FailErr(t, "answer the third", <-third)
	})
}

// A board is published without waiting. It says that the result is not judged yet,
// and is published again once, with the answer.
func TestPublishingWaitsForNoLook(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		l := &looker{hold: make(chan struct{})}
		service, open, _ := looked(t, l)
		again := make(chan struct{}, 4)
		service.SetRepublish(func(context.Context, string, string) { again <- struct{}{} })
		for range 3 {
			if plan := service.Published(open); len(plan.Entries) != 1 || plan.Entries[0].Merge != api.WorkerMergeOutlookPending {
				t.Fatalf("before the look ended the board shows %+v", plan)
			}
		}
		<-l.started
		close(l.hold)
		<-again
		if plan := service.Published(open); plan.Entries[0].Merge != api.WorkerMergeOutlookJudged || l.looks.Load() != 1 {
			t.Fatalf("after %d looks the board shows %+v", l.looks.Load(), plan)
		}
	})
}

// A long look at one chat holds up no other chat's board.
func TestBoardsOfOtherChatsAreLookedAtMeanwhile(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		l := &looker{hold: make(chan struct{})}
		service, open, _ := looked(t, l)
		other := open
		other.SessionID = "other chat"
		other.Tasks = slices.Clone(open.Tasks)
		other.Tasks[0].ParentSessionID = other.SessionID
		service.Published(open)
		<-l.started
		service.Published(other)
		<-l.started
		close(l.hold)
	})
}

// A look for a board ends with its chat, and with the engine.
func TestALookForABoardEndsWithItsChat(t *testing.T) {
	for name, end := range map[string]func(*promotionstate.Service){
		"chat":   func(s *promotionstate.Service) { s.Forget(lookedChat) },
		"engine": func(s *promotionstate.Service) { s.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				l := &looker{hold: make(chan struct{})}
				service, open, _ := looked(t, l)
				service.Published(open)
				<-l.started
				end(service)
				<-l.ended
			})
		})
	}
}
