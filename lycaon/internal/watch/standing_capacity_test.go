package watch_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSamplerCapacityTransfersAtomicallyAcrossKeepEditAndResume(t *testing.T) {
	ctx := t.Context()
	h := newStandingHarness(t, time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
	file := awaitstore.Condition{Kind: "file_change", Root: "repo", Path: "watched.txt"}
	pair := []awaitstore.Condition{file, {Kind: "git_ref", Root: "repo", Ref: "refs/heads/main"}}
	owner := watch.Owner{Kind: watch.OwnerSession, SessionID: "chat-1", ProjectID: h.projectID}
	auth := watch.Authority{ProjectDir: h.rootDir, Roots: []watch.WatchRootGrant{{RootID: h.rootID, Label: "repo", Path: h.rootDir}}}
	registerFile := func() watch.RegisterReceipt {
		t.Helper()
		reg, err := h.store.Register(ctx, watch.RegisterRequest{Owner: owner, Authority: auth, Conditions: []awaitstore.Condition{file}, Repeat: true})
		testutil.FailErr(t, "register file", err)
		return reg
	}
	full := func(err error) {
		t.Helper()
		var capErr *watch.CapacityError
		if !errors.As(err, &capErr) || capErr.SamplerLimit != watch.MaxSamplerSubscribers {
			t.Fatalf("wanted sampler capacity result, got %v", err)
		}
	}
	source := registerFile()
	for slots := watch.MaxSamplerSubscribers - 1; slots > 0; slots -= api.AgentWatchConditionsMaxItems {
		session := fmt.Sprintf("fill-%d", slots)
		testdbseed.InsertSession(t, h.db, session, h.projectID)
		req := watch.RegisterRequest{Owner: watch.Owner{Kind: watch.OwnerSession, ProjectID: h.projectID, SessionID: session}, Repeat: true, Authority: watch.Authority{LoopbackGranted: true}}
		for n := range min(slots, api.AgentWatchConditionsMaxItems) {
			port := uint16(5000 + n)
			req.Authority.LoopbackPorts = append(req.Authority.LoopbackPorts, port)
			req.Conditions = append(req.Conditions, awaitstore.Condition{Kind: "port_ready", Host: "127.0.0.1", Port: port})
		}
		_, err := h.store.Register(ctx, req)
		testutil.FailErr(t, "fill sampler", err)
	}
	in := watch.StandingWatchInput{Name: "Watch file", Prompt: "Review", Conditions: pair, ProjectID: h.projectID}
	_, _, err := h.engine.KeepAgentWatch(ctx, h.ownerID, owner.SessionID, source.Handle, in, 0)
	full(err)
	in.Conditions = []awaitstore.Condition{file}
	kept, receipt, err := h.engine.KeepAgentWatch(ctx, h.ownerID, owner.SessionID, source.Handle, in, 0)
	testutil.FailErr(t, "transfer last slot", err)
	if receipt.StandingWatchID != kept.WatchID || receipt.Outcome != watch.OutcomeKept {
		t.Fatalf("unexpected handoff: %+v", receipt)
	}
	_, err = h.engine.Update(ctx, h.ownerID, h.projectID, kept.WatchID, kept.Revision, watch.StandingWatchPatch{Conditions: pair})
	full(err)
	paused, err := h.engine.Pause(ctx, h.ownerID, h.projectID, kept.WatchID, kept.Revision)
	testutil.FailErr(t, "pause unchanged revision", err)
	if len(paused.Conditions) != 1 {
		t.Fatalf("failed edit leaked: %+v", paused)
	}
	peer := registerFile()
	_, err = h.engine.Resume(ctx, h.ownerID, h.projectID, kept.WatchID, paused.Revision)
	full(err)
	_, err = h.store.Cancel(ctx, owner, peer.Handle)
	testutil.FailErr(t, "free capacity", err)
	_, err = h.engine.Resume(ctx, h.ownerID, h.projectID, kept.WatchID, paused.Revision)
	testutil.FailErr(t, "resume unchanged revision", err)
}
