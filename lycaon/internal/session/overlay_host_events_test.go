package session

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubOverlayRejecter struct {
	rejectOut api.OverlayRejectOutcome
	rejectErr error
}

func (s *stubOverlayRejecter) GiveUpOverlay(context.Context, string, string, func([]string) error) (api.OverlayRejectOutcome, error) {
	return s.rejectOut, s.rejectErr
}

func (*stubOverlayRejecter) LeftByInterruptedMerge(context.Context, string) ([]string, error) {
	return nil, nil
}

func (*stubOverlayRejecter) DiscardUnreadable(context.Context, string, string) error { return nil }

func setupHostEventManager(t *testing.T, rejecter projectcontrol.OpenChanges) (*Host, string) {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	store := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := store.Sessions.Create(context.Background(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.SessionLimits{}, Cost: nil}, nil)
	mgr.ProjectControl.SetOpenChanges(rejecter)
	return mgr, sess.ID
}

func transcriptContent(t *testing.T, mgr *Host, sessionID string) []string {
	t.Helper()
	msgs, err := mgr.Runner.Transcript.GetMessages(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Content)
	}
	return out
}

func TestManagerRejectOverlayAppendsHostEventAndParentRejectedBanner(t *testing.T) {
	stub := &stubOverlayRejecter{
		rejectOut: api.OverlayRejectOutcome{
			OverlayID: "ov-grep",
			Reason:    "superseded",
			Orphaned:  []string{"ov-grep-followup", "ov-grep-tests"},
		},
	}
	mgr, sessionID := setupHostEventManager(t, stub)

	out, err := mgr.ProjectControl.GiveUpChange(context.Background(), sessionID, "ov-grep", "superseded", nil)
	if err != nil {
		t.Fatalf("RejectOverlay: %v", err)
	}
	if len(out.Orphaned) != 2 {
		t.Fatalf("orphaned=%v want 2", out.Orphaned)
	}
	contents := transcriptContent(t, mgr, sessionID)
	if len(contents) != 1 {
		t.Fatalf("transcript len=%d want 1", len(contents))
	}
	if !strings.HasPrefix(contents[0], hostmarker.OverlayRejectEventPrefix) {
		t.Fatalf("transcript prefix missing: %q", contents[0])
	}
	if !strings.Contains(contents[0], `"reason":"superseded"`) {
		t.Fatalf("transcript missing reason payload: %q", contents[0])
	}
	if got := strings.Count(contents[0], "Code: OVERLAY_PARENT_REJECTED"); got != 2 {
		t.Fatalf("OVERLAY_PARENT_REJECTED banner count=%d want 2; got=%q", got, contents[0])
	}
	for _, child := range []string{"ov-grep-followup", "ov-grep-tests"} {
		if !strings.Contains(contents[0], child) {
			t.Fatalf("transcript missing child %q in banners; got=%q", child, contents[0])
		}
	}
}

func TestManagerRejectOverlayRetriesProjectPromotion(t *testing.T) {
	mgr, sessionID := setupHostEventManager(t, &stubOverlayRejecter{rejectOut: api.OverlayRejectOutcome{OverlayID: "overlay-1"}})
	var retriedProjectID string
	mgr.Admission.SetPromotion(func(_ context.Context, projectID string) {
		retriedProjectID = projectID
	})

	_, err := mgr.ProjectControl.GiveUpChange(context.Background(), sessionID, "overlay-1", "not needed", nil)
	testutil.FailErr(t, "resolve overlay", err)
	if retriedProjectID != testdbseed.DefaultProjectID {
		t.Fatalf("retried project = %q want %q", retriedProjectID, testdbseed.DefaultProjectID)
	}
}

func TestFormatOverlayHostToolContent(t *testing.T) {
	content, err := projectcontrol.FormatOverlayHostToolContent(hostmarker.OverlayPromoteEventPrefix, map[string]any{"job_id": "job-a"}, "")
	if err != nil {
		t.Fatalf("projectcontrol.FormatOverlayHostToolContent: %v", err)
	}
	if !strings.HasPrefix(content, hostmarker.OverlayPromoteEventPrefix) {
		t.Fatalf("content = %q want promote prefix", content)
	}
	if !strings.Contains(content, "job-a") {
		t.Fatalf("content = %q want payload", content)
	}
}

func TestAppendHostEventPublishesOrd(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	store := storetest.New(t, testdbseed.DefaultProjectID)
	hub := events.NewMemoryHub()
	pub := &events.Publisher{Hub: hub}
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetEventPublisher(pub)
	projectID := attachTestProject(t, mgr, store)

	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: projectID}, projectID)
	testutil.FailErr(t, "create session", err)

	ch, unsub, err := hub.Subscribe(ctx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	t.Cleanup(unsub)

	testutil.FailErr(t, "appendHostEvent", mgr.ProjectControl.AppendHostEvent(ctx, sess.ID, hostmarker.OverlayPromoteEventPrefix, map[string]any{"job_id": "j1"}, ""))

	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages", err)
	if len(msgs) != 1 || msgs[0].Ord != 1 {
		t.Fatalf("store msgs = %+v want one row ord=1", msgs)
	}

	ev := waitParentMessageAppend(t, ch, sess.ID, msgs[0].ID)
	if ev.Message.Ord != 1 {
		t.Fatalf("SSE ord = %d want 1", ev.Message.Ord)
	}
}
