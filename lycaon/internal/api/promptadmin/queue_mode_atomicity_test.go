package promptadmin

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func subscribeSessionAndQueueEvents(t *testing.T, routes sessionRoutes) (<-chan wire.EventEnvelope, func()) {
	t.Helper()
	testutil.FailErr(t, "flush setup outbox events", routes.outbox.Wait(t.Context()))
	ch, unsub, err := routes.events.Subscribe(t.Context(), events.Subscription{Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe events", err)
	t.Cleanup(unsub)
	return ch, unsub
}

func eventMatchesSession(env wire.EventEnvelope, sessionID string) bool {
	if sessionID == "" {
		return true
	}
	if env.Scope.SessionID == sessionID {
		return true
	}
	if env.Topic == wire.EventTopicSession {
		var payload wire.SessionEvent
		if err := json.Unmarshal(env.Data, &payload); err == nil && payload.ID == sessionID {
			return true
		}
	}
	return false
}

func drainMatchingEvents(t *testing.T, routes sessionRoutes, ch <-chan wire.EventEnvelope, sessionID string, topics ...wire.EventTopic) []wire.EventEnvelope {
	t.Helper()
	testutil.FailErr(t, "wait outbox", routes.outbox.Wait(t.Context()))
	want := make(map[wire.EventTopic]bool, len(topics))
	for _, topic := range topics {
		want[topic] = true
	}
	var out []wire.EventEnvelope
	for {
		select {
		case env, ok := <-ch:
			if !ok {
				return out
			}
			if want[env.Topic] && eventMatchesSession(env, sessionID) {
				out = append(out, env)
			}
		default:
			return out
		}
	}
}

func waitForSessionModeEvent(t *testing.T, ch <-chan wire.EventEnvelope, sessionID string, wantMode wire.SessionMode) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case env, ok := <-ch:
			if !ok {
				t.Fatalf("event stream closed before session mode=%s arrived", wantMode)
			}
			if env.Topic != wire.EventTopicSession {
				continue
			}
			var payload wire.SessionEvent
			if err := json.Unmarshal(env.Data, &payload); err == nil && payload.ID == sessionID && payload.Mode == wantMode {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for session event with mode=%s", wantMode)
		}
	}
}

func TestQueueModeUpgradeIsAtomicOnRefusalsAndSuccess(t *testing.T) {
	t.Run("stale revision on send leaves mode and events unchanged", testQueueModeStaleRevisionSend)
	t.Run("stale revision on fire_now leaves mode and events unchanged", testQueueModeStaleRevisionFireNow)
	t.Run("empty queue on send leaves mode, queue, and events unchanged", testQueueModeEmptySend)
	t.Run("empty queue on fire_now leaves mode, queue, and events unchanged", testQueueModeEmptyFireNow)
	t.Run("unknown item_ids on fire_now leaves mode and events unchanged", testQueueModeUnknownItemFireNow)
	t.Run("busy send rolls back mode and emits no events when receipt update fails", testQueueModeBusySendReceiptRollback)
	t.Run("worker child with queued item refuses mode upgrade without changing root or draft", testQueueModeWorkerChildRefusal)
	t.Run("busy send succeeds atomically with mode upgrade, continuation, and published event", testQueueModeBusySendSuccess)
	t.Run("idle send and fire_now succeed atomically with mode upgrade", testQueueModeIdleSendAndFireNowSuccess)
}

func testQueueModeStaleRevisionSend(t *testing.T) {
	routes := newSessionRoutes(t)
	root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "set ask", err)
	itemID := uuid.NewString()
	draft := routes.submission.Sessions.RewindRuntime.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "queued msg", 1, time.Now().UTC(), nil)
	evCh, _ := subscribeSessionAndQueueEvents(t, routes)

	w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
		`{"op":"send","mode":"agent","expected_revision":`+itoa(draft.Revision+9)+`}`)
	if w.Code != http.StatusConflict || responseCode(t, w) != wire.ApiErrorCodeQueueRevisionConflict {
		t.Fatalf("status=%d body=%s, want 409 queue_revision_conflict", w.Code, w.Body.String())
	}
	afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
	testutil.FailErr(t, "read mode", err)
	afterDraft := routes.submission.Sessions.Chats.Drafts.Snapshot(root.ID)
	if afterMode.Mode != wire.SessionModeAsk || afterDraft.Revision != draft.Revision || afterDraft.Sending {
		t.Fatalf("refused stale send mutated state: mode=%s draft=%+v", afterMode.Mode, afterDraft)
	}
	if got := drainMatchingEvents(t, routes, evCh, root.ID, wire.EventTopicSession, wire.EventTopicQueue); len(got) != 0 {
		t.Fatalf("refused stale send emitted events: %+v", got)
	}
}

func testQueueModeStaleRevisionFireNow(t *testing.T) {
	routes := newSessionRoutes(t)
	root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "set ask", err)
	itemID := uuid.NewString()
	draft := routes.submission.Sessions.RewindRuntime.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "queued msg", 1, time.Now().UTC(), nil)
	evCh, _ := subscribeSessionAndQueueEvents(t, routes)

	w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
		`{"op":"fire_now","mode":"agent","item_ids":["`+itemID+`"],"expected_revision":`+itoa(draft.Revision+9)+`}`)
	if w.Code != http.StatusConflict || responseCode(t, w) != wire.ApiErrorCodeQueueRevisionConflict {
		t.Fatalf("status=%d body=%s, want 409 queue_revision_conflict", w.Code, w.Body.String())
	}
	afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
	testutil.FailErr(t, "read mode", err)
	afterDraft := routes.submission.Sessions.Chats.Drafts.Snapshot(root.ID)
	if afterMode.Mode != wire.SessionModeAsk || afterDraft.Revision != draft.Revision || len(afterDraft.QueueItems) != 1 || afterDraft.QueueItems[0].ID != itemID {
		t.Fatalf("refused stale fire_now mutated state: mode=%s draft=%+v", afterMode.Mode, afterDraft)
	}
	if got := drainMatchingEvents(t, routes, evCh, root.ID, wire.EventTopicSession, wire.EventTopicQueue); len(got) != 0 {
		t.Fatalf("refused stale fire_now emitted events: %+v", got)
	}
}

func testQueueModeEmptySend(t *testing.T) {
	routes := newSessionRoutes(t)
	root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "set ask", err)
	draft := routes.submission.Sessions.Chats.Drafts.Snapshot(root.ID)
	evCh, _ := subscribeSessionAndQueueEvents(t, routes)

	w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
		`{"op":"send","mode":"agent","expected_revision":`+itoa(draft.Revision)+`}`)
	if w.Code < 400 {
		t.Fatalf("expected error for empty queue send, got %d body=%s", w.Code, w.Body.String())
	}
	afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
	testutil.FailErr(t, "read mode", err)
	afterDraft := routes.submission.Sessions.Chats.Drafts.Snapshot(root.ID)
	if afterMode.Mode != wire.SessionModeAsk || afterDraft.Revision != draft.Revision || len(afterDraft.QueueItems) != 0 || afterDraft.Sending {
		t.Fatalf("refused empty send mutated state: mode=%s draft=%+v", afterMode.Mode, afterDraft)
	}
	if got := drainMatchingEvents(t, routes, evCh, root.ID, wire.EventTopicSession, wire.EventTopicQueue); len(got) != 0 {
		t.Fatalf("refused empty send emitted events: %+v", got)
	}
}

func testQueueModeEmptyFireNow(t *testing.T) {
	routes := newSessionRoutes(t)
	root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "set ask", err)
	draft := routes.submission.Sessions.Chats.Drafts.Snapshot(root.ID)
	evCh, _ := subscribeSessionAndQueueEvents(t, routes)

	for _, payload := range []string{
		`{"op":"fire_now","mode":"agent","item_ids":[],"expected_revision":` + itoa(draft.Revision) + `}`,
		`{"op":"fire_now","mode":"agent","item_ids":["` + uuid.NewString() + `"],"expected_revision":` + itoa(draft.Revision) + `}`,
	} {
		w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue", payload)
		if w.Code < 400 {
			t.Fatalf("expected error for empty queue fire_now (%s), got %d body=%s", payload, w.Code, w.Body.String())
		}
		afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
		testutil.FailErr(t, "read mode", err)
		afterDraft := routes.submission.Sessions.Chats.Drafts.Snapshot(root.ID)
		if afterMode.Mode != wire.SessionModeAsk || afterDraft.Revision != draft.Revision || len(afterDraft.QueueItems) != 0 || afterDraft.Sending {
			t.Fatalf("refused empty fire_now mutated state: mode=%s draft=%+v", afterMode.Mode, afterDraft)
		}
		if got := drainMatchingEvents(t, routes, evCh, root.ID, wire.EventTopicSession, wire.EventTopicQueue); len(got) != 0 {
			t.Fatalf("refused empty fire_now emitted events: %+v", got)
		}
	}
}

func testQueueModeUnknownItemFireNow(t *testing.T) {
	routes := newSessionRoutes(t)
	root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "set ask", err)
	itemID := uuid.NewString()
	draft := routes.submission.Sessions.RewindRuntime.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "queued msg", 1, time.Now().UTC(), nil)
	evCh, _ := subscribeSessionAndQueueEvents(t, routes)

	unknownID := uuid.NewString()
	w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
		`{"op":"fire_now","mode":"agent","item_ids":["`+unknownID+`"],"expected_revision":`+itoa(draft.Revision)+`}`)
	if w.Code < 400 {
		t.Fatalf("expected error for unknown item_ids, got %d", w.Code)
	}
	afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
	testutil.FailErr(t, "read mode", err)
	afterDraft := routes.submission.Sessions.Chats.Drafts.Snapshot(root.ID)
	if afterMode.Mode != wire.SessionModeAsk || afterDraft.Revision != draft.Revision {
		t.Fatalf("refused fire_now mutated state: mode=%s draft=%+v", afterMode.Mode, afterDraft)
	}
	if got := drainMatchingEvents(t, routes, evCh, root.ID, wire.EventTopicSession, wire.EventTopicQueue); len(got) != 0 {
		t.Fatalf("refused fire_now emitted events: %+v", got)
	}
}

func testQueueModeBusySendReceiptRollback(t *testing.T) {
	routes := newSessionRoutes(t)
	root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "set ask", err)
	// Create a queued submission, then cancel it in SQL so UpdateQueuedPromptSubmissionInput affects 0 rows.
	itemID := uuid.NewString()
	_, _, err = routes.store.Submissions.PutPromptSubmission(t.Context(), store.PromptSubmission{
		ID: itemID, SessionID: root.ID, ProjectID: root.ProjectID, SubmittedBy: root.OwnerPersonID,
		InputDigest: itemID, InputJSON: `{"turn_kind":"user","text":"queued msg"}`, Origin: store.PromptSubmissionOriginUser,
	})
	testutil.FailErr(t, "put submission", err)
	testutil.FailErr(t, "cancel submission", routes.store.Submissions.CancelQueuedPromptSubmissions(t.Context(), []string{itemID}))
	err = routes.store.Sessions.UpdateSession(t.Context(), root.ID, func(s *wire.Session) {
		s.Status = wire.SessionStatusBusy
	})
	testutil.FailErr(t, "set busy", err)
	draft := routes.submission.Sessions.RewindRuntime.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "queued msg", 1, time.Now().UTC(), nil)
	evCh, _ := subscribeSessionAndQueueEvents(t, routes)

	w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
		`{"op":"send","mode":"agent","expected_revision":`+itoa(draft.Revision)+`}`)
	if w.Code < 400 {
		t.Fatalf("expected error when receipt is no longer editable, got %d", w.Code)
	}
	afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
	testutil.FailErr(t, "read mode", err)
	afterDraft := routes.submission.Sessions.Chats.Drafts.Snapshot(root.ID)
	if afterMode.Mode != wire.SessionModeAsk || afterDraft.Revision != draft.Revision || afterDraft.Sending {
		t.Fatalf("failed continuation leaked state: mode=%s draft=%+v", afterMode.Mode, afterDraft)
	}
	if got := drainMatchingEvents(t, routes, evCh, root.ID, wire.EventTopicSession, wire.EventTopicQueue); len(got) != 0 {
		t.Fatalf("failed continuation emitted events: %+v", got)
	}
}

func testQueueModeWorkerChildRefusal(t *testing.T) {
	routes := newSessionRoutes(t)
	root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "set ask", err)
	child, err := routes.store.Sessions.CreateChild(t.Context(), root, wire.SpawnChildRequest{AgentType: "repo-researcher"})
	testutil.FailErr(t, "create child", err)
	itemID := uuid.NewString()
	draft := routes.submission.Sessions.RewindRuntime.Queue.AppendOrdered(child.ID, itemID, root.OwnerPersonID, "child msg", 1, time.Now().UTC(), nil)
	evCh, _ := subscribeSessionAndQueueEvents(t, routes)

	w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+child.ID+"/queue",
		`{"op":"send","mode":"agent","expected_revision":`+itoa(draft.Revision)+`}`)
	if w.Code != http.StatusBadRequest || responseCode(t, w) != wire.ApiErrorCodeInvalidRequest {
		t.Fatalf("status=%d body=%s, want 400 invalid_request", w.Code, w.Body.String())
	}
	afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
	testutil.FailErr(t, "read root mode", err)
	afterDraft := routes.submission.Sessions.Chats.Drafts.Snapshot(child.ID)
	if afterMode.Mode != wire.SessionModeAsk || afterDraft.Revision != draft.Revision || afterDraft.Sending {
		t.Fatalf("child refusal mutated state: root mode=%s child draft=%+v", afterMode.Mode, afterDraft)
	}
	if got := drainMatchingEvents(t, routes, evCh, root.ID, wire.EventTopicSession, wire.EventTopicQueue); len(got) != 0 {
		t.Fatalf("child refusal emitted events: %+v", got)
	}
}

func testQueueModeBusySendSuccess(t *testing.T) {
	routes := newSessionRoutes(t)
	root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "set ask", err)
	itemID := uuid.NewString()
	_, _, err = routes.store.Submissions.PutPromptSubmission(t.Context(), store.PromptSubmission{
		ID: itemID, SessionID: root.ID, ProjectID: root.ProjectID, SubmittedBy: root.OwnerPersonID,
		InputDigest: itemID, InputJSON: `{"turn_kind":"user","text":"queued msg"}`, Origin: store.PromptSubmissionOriginUser,
	})
	testutil.FailErr(t, "put submission", err)
	err = routes.store.Sessions.UpdateSession(t.Context(), root.ID, func(s *wire.Session) {
		s.Status = wire.SessionStatusBusy
	})
	testutil.FailErr(t, "set busy", err)
	draft := routes.submission.Sessions.RewindRuntime.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "queued msg", 1, time.Now().UTC(), nil)
	evCh, _ := subscribeSessionAndQueueEvents(t, routes)

	w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
		`{"op":"send","mode":"agent","expected_revision":`+itoa(draft.Revision)+`}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s, want 200", w.Code, w.Body.String())
	}
	var out wire.QueueDraft
	testutil.FailErr(t, "decode draft", json.Unmarshal(w.Body.Bytes(), &out))
	afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
	testutil.FailErr(t, "read mode", err)
	if afterMode.Mode != wire.SessionModeAgent || !out.Sending || out.Revision != draft.Revision+1 {
		t.Fatalf("unexpected busy send result: mode=%s draft=%+v", afterMode.Mode, out)
	}
	sub, err := routes.store.Submissions.GetPromptSubmission(t.Context(), itemID)
	testutil.FailErr(t, "get submission", err)
	in, err := promptinput.FromSubmission(sub)
	testutil.FailErr(t, "decode submission input", err)
	if !in.Continuation {
		t.Fatal("busy send did not persist continuation=true")
	}
	waitForSessionModeEvent(t, evCh, root.ID, wire.SessionModeAgent)
}

func testQueueModeIdleSendAndFireNowSuccess(t *testing.T) {
	routes := newSessionRoutes(t)
	root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "set ask", err)
	firstID := uuid.NewString()
	secondID := uuid.NewString()
	routes.submission.Sessions.RewindRuntime.Queue.AppendOrdered(root.ID, firstID, root.OwnerPersonID, "first", 1, time.Now().UTC(), nil)
	draft := routes.submission.Sessions.RewindRuntime.Queue.AppendOrdered(root.ID, secondID, root.OwnerPersonID, "second", 2, time.Now().UTC(), nil)
	evCh, _ := subscribeSessionAndQueueEvents(t, routes)

	w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
		`{"op":"fire_now","mode":"agent","item_ids":["`+secondID+`"],"expected_revision":`+itoa(draft.Revision)+`}`)
	if w.Code != http.StatusOK {
		t.Fatalf("fire_now status=%d body=%s", w.Code, w.Body.String())
	}
	var out wire.QueueDraft
	testutil.FailErr(t, "decode fire_now draft", json.Unmarshal(w.Body.Bytes(), &out))
	afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
	testutil.FailErr(t, "read mode", err)
	afterDraft := routes.submission.Sessions.Chats.Drafts.Snapshot(root.ID)
	if afterMode.Mode != wire.SessionModeAgent || len(out.QueueItems) != 2 || out.QueueItems[0].ID != secondID || len(afterDraft.QueueItems) != 2 || afterDraft.QueueItems[0].ID != secondID {
		t.Fatalf("fire_now did not upgrade and reorder: mode=%s out=%+v stored=%+v", afterMode.Mode, out, afterDraft)
	}
	waitForSessionModeEvent(t, evCh, root.ID, wire.SessionModeAgent)

	// Idle send with mode upgrade on a fresh Ask session.
	routes2 := newSessionRoutes(t)
	root2, err := routes2.store.Sessions.SetMode(t.Context(), routes2.sessionID, wire.SessionModeAsk)
	testutil.FailErr(t, "set ask", err)
	itemID := uuid.NewString()
	draft2 := routes2.submission.Sessions.RewindRuntime.Queue.AppendOrdered(root2.ID, itemID, root2.OwnerPersonID, "idle msg", 1, time.Now().UTC(), nil)
	evCh2, _ := subscribeSessionAndQueueEvents(t, routes2)

	w2 := routes2.serve(t, http.MethodPatch, "/v1/sessions/"+root2.ID+"/queue",
		`{"op":"send","mode":"agent","expected_revision":`+itoa(draft2.Revision)+`}`)
	if w2.Code != http.StatusOK {
		t.Fatalf("idle send status=%d body=%s", w2.Code, w2.Body.String())
	}
	afterMode2, err := routes2.store.ResolveEffectiveMode(t.Context(), root2.ID)
	testutil.FailErr(t, "read mode 2", err)
	afterDraft2 := routes2.submission.Sessions.Chats.Drafts.Snapshot(root2.ID)
	if afterMode2.Mode != wire.SessionModeAgent || !afterDraft2.Sending || afterDraft2.Revision != draft2.Revision+1 {
		t.Fatalf("idle send did not upgrade mode and queue: mode=%s draft=%+v", afterMode2.Mode, afterDraft2)
	}
	waitForSessionModeEvent(t, evCh2, root2.ID, wire.SessionModeAgent)
}

func TestQueueModeConcurrentSendAndRemovalPreserveAtomicity(t *testing.T) {
	for i := 0; i < 8; i++ {
		routes := newSessionRoutes(t)
		root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
		testutil.FailErr(t, "set ask", err)
		itemID := uuid.NewString()
		_, _, err = routes.store.Submissions.PutPromptSubmission(t.Context(), store.PromptSubmission{
			ID: itemID, SessionID: root.ID, ProjectID: root.ProjectID, SubmittedBy: root.OwnerPersonID,
			InputDigest: itemID, InputJSON: `{"turn_kind":"user","text":"race msg"}`, Origin: store.PromptSubmissionOriginUser,
		})
		testutil.FailErr(t, "put submission", err)
		err = routes.store.Sessions.UpdateSession(t.Context(), root.ID, func(s *wire.Session) {
			s.Status = wire.SessionStatusBusy
		})
		testutil.FailErr(t, "set busy", err)
		draft := routes.submission.Sessions.RewindRuntime.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "race msg", 1, time.Now().UTC(), nil)
		evCh, _ := subscribeSessionAndQueueEvents(t, routes)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var sendCode, removeCode int
		var sendBody []byte
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
				`{"op":"send","mode":"agent","expected_revision":`+itoa(draft.Revision)+`}`)
			sendCode = w.Code
			sendBody = append([]byte(nil), w.Body.Bytes()...)
		}()
		go func() {
			defer wg.Done()
			<-start
			w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
				`{"op":"remove","item_ids":["`+itemID+`"],"expected_revision":`+itoa(draft.Revision)+`}`)
			removeCode = w.Code
		}()
		close(start)
		wg.Wait()

		afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
		testutil.FailErr(t, "read mode", err)
		afterDraft := routes.submission.Sessions.Chats.Drafts.Snapshot(root.ID)

		switch {
		case sendCode == http.StatusOK && removeCode == http.StatusConflict:
			var sendOut wire.QueueDraft
			testutil.FailErr(t, "decode send draft", json.Unmarshal(sendBody, &sendOut))
			if afterMode.Mode != wire.SessionModeAgent || !sendOut.Sending || sendOut.Revision != draft.Revision+1 {
				t.Fatalf("iter %d: send won but state inconsistent: mode=%s sendOut=%+v", i, afterMode.Mode, sendOut)
			}
			waitForSessionModeEvent(t, evCh, root.ID, wire.SessionModeAgent)
		case removeCode == http.StatusOK && sendCode == http.StatusConflict:
			if afterMode.Mode != wire.SessionModeAsk || len(afterDraft.QueueItems) != 0 {
				t.Fatalf("iter %d: remove won but mode/draft leaked: mode=%s draft=%+v", i, afterMode.Mode, afterDraft)
			}
			for _, env := range drainMatchingEvents(t, routes, evCh, root.ID, wire.EventTopicSession) {
				var payload wire.SessionEvent
				if err := json.Unmarshal(env.Data, &payload); err == nil && payload.Mode == wire.SessionModeAgent {
					t.Fatalf("iter %d: remove won but agent mode event was published: %+v", i, payload)
				}
			}
		default:
			t.Fatalf("iter %d: unexpected race outcomes send=%d remove=%d", i, sendCode, removeCode)
		}
	}
}
