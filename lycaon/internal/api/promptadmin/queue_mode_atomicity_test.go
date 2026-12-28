package promptadmin

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func countSessionOutboxEvents(t *testing.T, routes sessionRoutes, sessionID string) int {
	t.Helper()
	var n int
	err := routes.store.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM event_outbox WHERE topic = ? AND session_id = ?`,
		string(wire.EventTopicSession),
		sessionID,
	).Scan(&n)
	testutil.FailErr(t, "count session outbox events", err)
	return n
}

func TestQueueModeUpgradeIsAtomicOnRefusalsAndSuccess(t *testing.T) {
	t.Run("stale revision on send leaves mode and outbox unchanged", func(t *testing.T) {
		routes := newSessionRoutes(t)
		root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
		testutil.FailErr(t, "set ask", err)
		itemID := uuid.NewString()
		draft := routes.submission.Sessions.Resources.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "queued msg", 1, time.Now().UTC(), nil)
		beforeEvents := countSessionOutboxEvents(t, routes, root.ID)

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
		if gotEvents := countSessionOutboxEvents(t, routes, root.ID); gotEvents != beforeEvents {
			t.Fatalf("refused stale send emitted session outbox event: before=%d after=%d", beforeEvents, gotEvents)
		}
	})

	t.Run("stale revision on fire_now leaves mode and outbox unchanged", func(t *testing.T) {
		routes := newSessionRoutes(t)
		root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
		testutil.FailErr(t, "set ask", err)
		itemID := uuid.NewString()
		draft := routes.submission.Sessions.Resources.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "queued msg", 1, time.Now().UTC(), nil)
		beforeEvents := countSessionOutboxEvents(t, routes, root.ID)

		w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
			`{"op":"fire_now","mode":"agent","item_ids":["`+itemID+`"],"expected_revision":`+itoa(draft.Revision+9)+`}`)
		if w.Code != http.StatusConflict || responseCode(t, w) != wire.ApiErrorCodeQueueRevisionConflict {
			t.Fatalf("status=%d body=%s, want 409 queue_revision_conflict", w.Code, w.Body.String())
		}
		afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
		testutil.FailErr(t, "read mode", err)
		if afterMode.Mode != wire.SessionModeAsk {
			t.Fatalf("refused stale fire_now mutated mode: %s", afterMode.Mode)
		}
		if gotEvents := countSessionOutboxEvents(t, routes, root.ID); gotEvents != beforeEvents {
			t.Fatalf("refused stale fire_now emitted session outbox event: before=%d after=%d", beforeEvents, gotEvents)
		}
	})

	t.Run("unknown item_ids on fire_now leaves mode and outbox unchanged", func(t *testing.T) {
		routes := newSessionRoutes(t)
		root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
		testutil.FailErr(t, "set ask", err)
		itemID := uuid.NewString()
		draft := routes.submission.Sessions.Resources.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "queued msg", 1, time.Now().UTC(), nil)
		beforeEvents := countSessionOutboxEvents(t, routes, root.ID)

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
		if gotEvents := countSessionOutboxEvents(t, routes, root.ID); gotEvents != beforeEvents {
			t.Fatalf("refused fire_now emitted session outbox event: before=%d after=%d", beforeEvents, gotEvents)
		}
	})

	t.Run("busy send rolls back mode and outbox when receipt update fails", func(t *testing.T) {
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
		draft := routes.submission.Sessions.Resources.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "queued msg", 1, time.Now().UTC(), nil)
		beforeEvents := countSessionOutboxEvents(t, routes, root.ID)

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
		if gotEvents := countSessionOutboxEvents(t, routes, root.ID); gotEvents != beforeEvents {
			t.Fatalf("failed continuation emitted session outbox event: before=%d after=%d", beforeEvents, gotEvents)
		}
	})

	t.Run("worker child with queued item refuses mode upgrade without changing root or draft", func(t *testing.T) {
		routes := newSessionRoutes(t)
		root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
		testutil.FailErr(t, "set ask", err)
		child, err := routes.store.Sessions.CreateChild(t.Context(), root, wire.SpawnChildRequest{AgentType: "repo-researcher"})
		testutil.FailErr(t, "create child", err)
		itemID := uuid.NewString()
		draft := routes.submission.Sessions.Resources.Queue.AppendOrdered(child.ID, itemID, root.OwnerPersonID, "child msg", 1, time.Now().UTC(), nil)
		beforeEvents := countSessionOutboxEvents(t, routes, root.ID)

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
		if gotEvents := countSessionOutboxEvents(t, routes, root.ID); gotEvents != beforeEvents {
			t.Fatalf("child refusal emitted outbox event: before=%d after=%d", beforeEvents, gotEvents)
		}
	})

	t.Run("busy send succeeds atomically with mode upgrade, continuation, and outbox event", func(t *testing.T) {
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
		draft := routes.submission.Sessions.Resources.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "queued msg", 1, time.Now().UTC(), nil)
		beforeEvents := countSessionOutboxEvents(t, routes, root.ID)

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
		if gotEvents := countSessionOutboxEvents(t, routes, root.ID); gotEvents <= beforeEvents {
			t.Fatalf("successful mode upgrade did not emit session outbox event: before=%d after=%d", beforeEvents, gotEvents)
		}
	})

	t.Run("idle send and fire_now succeed atomically with mode upgrade", func(t *testing.T) {
		routes := newSessionRoutes(t)
		root, err := routes.store.Sessions.SetMode(t.Context(), routes.sessionID, wire.SessionModeAsk)
		testutil.FailErr(t, "set ask", err)
		firstID := uuid.NewString()
		secondID := uuid.NewString()
		routes.submission.Sessions.Resources.Queue.AppendOrdered(root.ID, firstID, root.OwnerPersonID, "first", 1, time.Now().UTC(), nil)
		draft := routes.submission.Sessions.Resources.Queue.AppendOrdered(root.ID, secondID, root.OwnerPersonID, "second", 2, time.Now().UTC(), nil)

		w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
			`{"op":"fire_now","mode":"agent","item_ids":["`+secondID+`"],"expected_revision":`+itoa(draft.Revision)+`}`)
		if w.Code != http.StatusOK {
			t.Fatalf("fire_now status=%d body=%s", w.Code, w.Body.String())
		}
		var out wire.QueueDraft
		testutil.FailErr(t, "decode fire_now draft", json.Unmarshal(w.Body.Bytes(), &out))
		afterMode, err := routes.store.ResolveEffectiveMode(t.Context(), root.ID)
		testutil.FailErr(t, "read mode", err)
		if afterMode.Mode != wire.SessionModeAgent || len(out.QueueItems) != 2 || out.QueueItems[0].ID != secondID {
			t.Fatalf("fire_now did not upgrade and reorder: mode=%s draft=%+v", afterMode.Mode, out)
		}

		// Idle send with mode upgrade on a fresh Ask session.
		routes2 := newSessionRoutes(t)
		root2, err := routes2.store.Sessions.SetMode(t.Context(), routes2.sessionID, wire.SessionModeAsk)
		testutil.FailErr(t, "set ask", err)
		itemID := uuid.NewString()
		draft2 := routes2.submission.Sessions.Resources.Queue.AppendOrdered(root2.ID, itemID, root2.OwnerPersonID, "idle msg", 1, time.Now().UTC(), nil)
		w2 := routes2.serve(t, http.MethodPatch, "/v1/sessions/"+root2.ID+"/queue",
			`{"op":"send","mode":"agent","expected_revision":`+itoa(draft2.Revision)+`}`)
		if w2.Code != http.StatusOK {
			t.Fatalf("idle send status=%d body=%s", w2.Code, w2.Body.String())
		}
		afterMode2, err := routes2.store.ResolveEffectiveMode(t.Context(), root2.ID)
		testutil.FailErr(t, "read mode 2", err)
		if afterMode2.Mode != wire.SessionModeAgent {
			t.Fatalf("idle send did not upgrade mode: %s", afterMode2.Mode)
		}
	})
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
		draft := routes.submission.Sessions.Resources.Queue.AppendOrdered(root.ID, itemID, root.OwnerPersonID, "race msg", 1, time.Now().UTC(), nil)
		beforeEvents := countSessionOutboxEvents(t, routes, root.ID)

		start := make(chan struct{})
		var wg sync.WaitGroup
		var sendCode, removeCode int
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			w := routes.serve(t, http.MethodPatch, "/v1/sessions/"+root.ID+"/queue",
				`{"op":"send","mode":"agent","expected_revision":`+itoa(draft.Revision)+`}`)
			sendCode = w.Code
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
		afterEvents := countSessionOutboxEvents(t, routes, root.ID)

		switch {
		case sendCode == http.StatusOK && removeCode == http.StatusConflict:
			if afterMode.Mode != wire.SessionModeAgent || !afterDraft.Sending || afterEvents <= beforeEvents {
				t.Fatalf("iter %d: send won but state inconsistent: mode=%s draft=%+v events=%d->%d", i, afterMode.Mode, afterDraft, beforeEvents, afterEvents)
			}
		case removeCode == http.StatusOK && sendCode == http.StatusConflict:
			if afterMode.Mode != wire.SessionModeAsk || len(afterDraft.QueueItems) != 0 || afterEvents != beforeEvents {
				t.Fatalf("iter %d: remove won but mode/events leaked: mode=%s draft=%+v events=%d->%d", i, afterMode.Mode, afterDraft, beforeEvents, afterEvents)
			}
		default:
			t.Fatalf("iter %d: unexpected race outcomes send=%d remove=%d", i, sendCode, removeCode)
		}
	}
}
