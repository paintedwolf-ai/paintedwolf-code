package contextpreparation

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFocusCoalescesAndChangedCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var runs atomic.Int32
		var cancels atomic.Int32
		s := New(func(ctx context.Context, target Target) (Candidate, error) {
			return Candidate{Key: target.Session, Run: func(ctx context.Context) bool {
				runs.Add(1)
				<-ctx.Done()
				cancels.Add(1)
				return false
			}}, nil
		})
		s.Focus(t.Context(), "a", "p")
		synctest.Wait()
		for range 100 {
			s.Focus(t.Context(), "a", "p")
		}
		s.Changed("other", "p")
		synctest.Wait()
		if runs.Load() != 1 || cancels.Load() != 0 {
			t.Fatal("unchanged focus interrupted preparation")
		}
		s.Focus(t.Context(), "b", "p")
		synctest.Wait()
		if runs.Load() != 2 || cancels.Load() != 1 {
			t.Fatal("focus switch did not replace active preparation")
		}
		s.Stop()
		if err := s.Wait(t.Context()); err != nil {
			t.Fatalf("join preparation: %v", err)
		}
		if cancels.Load() != 2 {
			t.Fatal("shutdown did not join cancellation")
		}
		s.Focus(t.Context(), "c", "p")
		synctest.Wait()
		if runs.Load() != 2 {
			t.Fatal("work started after shutdown")
		}
	})
}

func TestCompletedCandidateAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var runs atomic.Int32
		s := New(func(context.Context, Target) (Candidate, error) {
			return Candidate{Key: "prefix", Run: func(context.Context) bool { return runs.Add(1) > 1 }}, nil
		})
		defer s.Stop()
		s.Focus(t.Context(), "a", "p")
		synctest.Wait()
		s.Retry("a")
		synctest.Wait()
		s.Retry("a")
		synctest.Wait()
		if runs.Load() != 2 {
			t.Fatal("miss was not retried or completed work was repeated")
		}
		s.Observe(api.EventTopicMessage, events.PublishKey{Session: "a", Project: "p"}, nil)
		synctest.Wait()
		if runs.Load() != 3 {
			t.Fatal("transcript change did not invalidate preparation")
		}
	})
}

func TestStopBeforeFocus(t *testing.T) {
	s := New(nil)
	s.Stop()
	s.Stop()
	if err := s.Wait(t.Context()); err != nil {
		t.Fatalf("join unused preparation: %v", err)
	}
}

func TestStaleBuildCannotRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var runs atomic.Int32
		s := New(func(ctx context.Context, target Target) (Candidate, error) {
			if target.Session == "a" {
				<-ctx.Done()
			}
			return Candidate{Key: target.Session, Run: func(context.Context) bool { runs.Add(1); return true }}, nil
		})
		defer s.Stop()
		s.Focus(t.Context(), "a", "p")
		synctest.Wait()
		s.Focus(t.Context(), "b", "p")
		synctest.Wait()
		if runs.Load() != 1 {
			t.Fatal("stale candidate reached the runner")
		}
	})
}

func TestBusyEventsSuspendAndDeletionForgetsFocus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var builds atomic.Int32
		s := New(func(context.Context, Target) (Candidate, error) {
			builds.Add(1)
			return Candidate{}, nil
		})
		defer s.Stop()
		s.Focus(t.Context(), "a", "p")
		synctest.Wait()
		s.Observe(api.EventTopicSession, events.PublishKey{}, api.SessionEvent{ID: "a", Status: api.SessionStatusBusy})
		for range 100 {
			s.Changed("a", "p")
		}
		synctest.Wait()
		if builds.Load() != 1 {
			t.Fatal("busy transcript updates rebuilt preparation")
		}
		s.Observe(api.EventTopicSession, events.PublishKey{}, api.SessionEvent{ID: "a", Status: api.SessionStatusIdle})
		synctest.Wait()
		if builds.Load() != 2 {
			t.Fatal("idle transition did not retry preparation")
		}
		s.Observe(api.EventTopicSession, events.PublishKey{}, api.SessionEvent{ID: "a", Action: api.SessionEventActionDeleted})
		s.Changed("", "")
		s.Retry("a")
		synctest.Wait()
		if builds.Load() != 2 {
			t.Fatal("deleted chat retained focus")
		}
	})
}

func TestHomeYieldsAndRestartsAfterForeground(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var runs, canceled atomic.Int32
		s := New(func(ctx context.Context, target Target) (Candidate, error) {
			if !target.Home || target.Mode != api.SessionModeAgent {
				t.Errorf("unexpected focus: %+v", target)
			}
			return Candidate{Key: "prefix", Run: func(ctx context.Context) bool { runs.Add(1); <-ctx.Done(); canceled.Add(1); return false }}, nil
		})
		go s.HoldHome(t.Context(), api.HomeStartChoices{})
		synctest.Wait()
		observe := func(id string, status api.SessionStatus) {
			s.Observe(api.EventTopicSession, events.PublishKey{}, api.SessionEvent{ID: id, Status: status})
			synctest.Wait()
		}
		observe("first", api.SessionStatusBusy)
		observe("second", api.SessionStatusBusy)
		observe("first", api.SessionStatusIdle)
		if runs.Load() != 1 || canceled.Load() != 1 {
			t.Fatalf("during foreground runs=%d canceled=%d", runs.Load(), canceled.Load())
		}
		observe("second", api.SessionStatusIdle)
		if runs.Load() != 2 {
			t.Fatalf("runs after foreground = %d", runs.Load())
		}
		s.Stop()
		if err := s.Wait(t.Context()); err != nil {
			t.Fatalf("stop: %v", err)
		}
	})
}

func TestOnlyLastHomeViewerCancelsPreparation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var runs, canceled atomic.Int32
		s := New(func(context.Context, Target) (Candidate, error) {
			return Candidate{Key: "home", Run: func(ctx context.Context) bool {
				runs.Add(1)
				<-ctx.Done()
				canceled.Add(1)
				return false
			}}, nil
		})
		defer s.Stop()
		first, closeFirst := context.WithCancel(t.Context())
		second, closeSecond := context.WithCancel(t.Context())
		go s.HoldHome(first, api.HomeStartChoices{})
		go s.HoldHome(second, api.HomeStartChoices{})
		synctest.Wait()
		closeFirst()
		synctest.Wait()
		if runs.Load() != 1 || canceled.Load() != 0 {
			t.Fatal("another visible Home lost its preparation")
		}
		closeSecond()
		synctest.Wait()
		s.Changed("", "")
		synctest.Wait()
		if runs.Load() != 1 || canceled.Load() != 1 {
			t.Fatal("hidden Home retained its preparation")
		}
	})
}

func TestPromptAffectingTopicsInvalidatePreparation(t *testing.T) {
	for _, topic := range api.AllEventTopicValues() {
		if topic == api.EventTopicSession {
			continue
		}
		t.Run(string(topic), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var runs atomic.Int32
				s := New(func(context.Context, Target) (Candidate, error) {
					return Candidate{Key: "prefix", Run: func(context.Context) bool { runs.Add(1); return true }}, nil
				})
				defer s.Stop()
				s.Focus(t.Context(), "a", "p")
				synctest.Wait()
				s.Observe(topic, events.PublishKey{Session: "a", Project: "p"}, nil)
				synctest.Wait()
				want := int32(1)
				if topic.IsPromptAffecting() {
					want = 2
				}
				if got := runs.Load(); got != want {
					t.Fatalf("runs = %d, want %d", got, want)
				}
			})
		})
	}
}
