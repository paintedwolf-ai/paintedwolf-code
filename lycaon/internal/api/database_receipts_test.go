package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// heldRequest stops a request at the first step after its body arrived.
type heldRequest struct {
	context.Context
	body            io.Reader
	received        atomic.Bool
	reached, resume chan struct{}
}

func (h *heldRequest) Read(p []byte) (int, error) {
	n, err := h.body.Read(p)
	if err == io.EOF {
		h.received.Store(true)
	}
	return n, err
}

func (h *heldRequest) Err() error {
	if h.received.CompareAndSwap(true, false) {
		close(h.reached)
		<-h.resume
	}
	return h.Context.Err()
}

// receiptChecks are the approved changes of one environment, each with the
// check of its receipt.
func receiptChecks(t *testing.T) (*workerHistoryTestEnv, map[string][2]databaseRequest) {
	t.Helper()
	e, requests := databaseRequests(t)
	pairs := map[string][2]databaseRequest{}
	for _, request := range requests {
		check := request
		switch body := request.body.(type) {
		case wire.DatabaseArchiveRequest:
			if body.Mode != "apply" {
				continue
			}
			body.Mode = "check"
			check.body = body
		case wire.InvestigationTransfer:
			if body.Action != "copy" {
				continue
			}
			body.Action = "check"
			check.body = body
		default:
			continue
		}
		pairs[request.operation] = [2]databaseRequest{request, check}
	}
	if len(pairs) != 2 {
		t.Fatalf("changes with a receipt: %d", len(pairs))
	}
	return e, pairs
}

// While a change runs, no answer about it settles that nothing was saved, and
// afterwards its receipt says what it saved.
func TestRunningDatabaseChangeIsNeverSettledAsUnsaved(t *testing.T) {
	_, all := receiptChecks(t)
	for operation := range all {
		t.Run(operation, func(t *testing.T) {
			e, pairs := receiptChecks(t)
			change, check := pairs[operation][0], pairs[operation][1]
			route := databaseOperations(t)[operation]
			data, err := json.Marshal(change.body)
			testutil.FailErr(t, "encode change", err)
			held := &heldRequest{Context: t.Context(), body: bytes.NewReader(data), reached: make(chan struct{}), resume: make(chan struct{})}
			req := newAuthedRequest(route.Method, strings.ReplaceAll(route.Path, "{id}", e.sessionID), held).WithContext(held)
			req.ContentLength = int64(len(data))
			answer, done := httptest.NewRecorder(), make(chan struct{})
			go func() {
				defer close(done)
				e.srv.ServeHTTP(answer, req)
			}()
			select {
			case <-held.reached:
			case <-done:
				t.Fatalf("the change was not held: %d %s", answer.Code, answer.Body.String())
			}
			for name, again := range map[string]databaseRequest{"check": check, "second request": change} {
				got := sendDatabaseRequest(t, t.Context(), e, route, again)
				var failure wire.ErrorResponse
				testutil.FailErr(t, "decode "+name, json.Unmarshal(got.Body.Bytes(), &failure))
				if !failure.Code.IsDatabaseCommitUnsettled() {
					t.Errorf("%s: %d %s", name, got.Code, got.Body.String())
				}
			}
			close(held.resume)
			<-done
			if answer.Code != http.StatusOK {
				t.Fatalf("change: %d %s", answer.Code, answer.Body.String())
			}
			if got := sendDatabaseRequest(t, t.Context(), e, route, check); got.Code != http.StatusOK {
				t.Errorf("receipt: %d %s", got.Code, got.Body.String())
			}
		})
	}
}

// A check may overtake the change it asks about. Once it says that nothing was
// saved, the change that arrives later saves nothing.
func TestCheckThatOvertakesItsDatabaseChangeStaysTrue(t *testing.T) {
	_, all := receiptChecks(t)
	for operation := range all {
		t.Run(operation, func(t *testing.T) {
			e, pairs := receiptChecks(t)
			change, check := pairs[operation][0], pairs[operation][1]
			route := databaseOperations(t)[operation]
			early := sendDatabaseRequest(t, t.Context(), e, route, check)
			var failure wire.ErrorResponse
			testutil.FailErr(t, "decode check", json.Unmarshal(early.Body.Bytes(), &failure))
			if early.Code == http.StatusOK || failure.Code.IsDatabaseCommitUnsettled() {
				t.Fatalf("early check: %d %s", early.Code, early.Body.String())
			}
			if late := sendDatabaseRequest(t, t.Context(), e, route, change); late.Code == http.StatusOK {
				t.Errorf("late change was saved: %s", late.Body.String())
			}
			if again := sendDatabaseRequest(t, t.Context(), e, route, check); again.Code != early.Code || again.Body.String() != early.Body.String() {
				t.Errorf("second check: %d %s, want %d %s", again.Code, again.Body.String(), early.Code, early.Body.String())
			}
		})
	}
}

// A chat that lost its view of a database learns nothing about a change it
// made there, least of all that nothing was saved.
func TestLostDatabaseAccessSettlesNoReceipt(t *testing.T) {
	losses := map[string]func(*testing.T, *workerHistoryTestEnv, databaseRequest) databaseRequest{
		"Ask mode": func(t *testing.T, e *workerHistoryTestEnv, check databaseRequest) databaseRequest {
			_, err := e.store.Sessions.SetMode(t.Context(), e.sessionID, wire.SessionModeAsk)
			testutil.FailErr(t, "set Ask mode", err)
			return check
		},
		"folder no longer offered": func(_ *testing.T, _ *workerHistoryTestEnv, check databaseRequest) databaseRequest {
			switch body := check.body.(type) {
			case wire.DatabaseArchiveRequest:
				body.RootID = uuid.NewString()
				check.body = body
			case wire.InvestigationTransfer:
				body.RootID = uuid.NewString()
				check.body = body
			}
			return check
		},
	}
	for name, lose := range losses {
		_, all := receiptChecks(t)
		for operation := range all {
			t.Run(name+"/"+operation, func(t *testing.T) {
				e, pairs := receiptChecks(t)
				route := databaseOperations(t)[operation]
				if got := sendDatabaseRequest(t, t.Context(), e, route, pairs[operation][0]); got.Code != http.StatusOK {
					t.Fatalf("change: %d %s", got.Code, got.Body.String())
				}
				got := sendDatabaseRequest(t, t.Context(), e, route, lose(t, e, pairs[operation][1]))
				var failure wire.ErrorResponse
				testutil.FailErr(t, "decode check", json.Unmarshal(got.Body.Bytes(), &failure))
				if failure.Code == "" || failure.Code.IsDatabaseReceiptRefusal() {
					t.Errorf("check: %d %s", got.Code, got.Body.String())
				}
			})
		}
	}
}

// Every open investigation transfer settles through its receipt check, even
// after the worker's table is dropped or the worker itself is gone.
func TestInvestigationReceiptCheckSettlesWhenWorkerOrTableIsGone(t *testing.T) {
	ctx := t.Context()
	e, root, run, taskID := activeInvestigation(t)

	route := databaseOperations(t)["transferSessionInvestigation"]
	review := func(adopt bool) wire.InvestigationTransfer {
		t.Helper()
		w := httptest.NewRecorder()
		e.srv.ServeHTTP(w, newAuthedRequest(http.MethodGet, "/v1/sessions/"+e.sessionID+"/investigations?root_id="+root, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("list investigations: %d %s", w.Code, w.Body.String())
		}
		var opts wire.InvestigationOptions
		testutil.FailErr(t, "decode offers", json.Unmarshal(w.Body.Bytes(), &opts))
		for _, item := range opts.Offers {
			if item.Adopt == adopt {
				return wire.InvestigationTransfer{
					Action: "check", Owner: item.Owner, RootID: root,
					OperationID: uuid.NewString(), Digest: item.Digest,
					Adopt: adopt, Destination: "copied",
				}
			}
		}
		t.Fatalf("no offer for adopt=%t: %+v", adopt, opts.Offers)
		return wire.InvestigationTransfer{}
	}

	forkCheck := review(false)
	// Dropping the source table before checking a fork settles as unsaved.
	run(e.sessionID, "DROP TABLE tasks")
	got := sendDatabaseRequest(t, ctx, e, route, databaseRequest{body: forkCheck})
	var failure wire.ErrorResponse
	testutil.FailErr(t, "decode dropped-table check", json.Unmarshal(got.Body.Bytes(), &failure))
	if got.Code != http.StatusBadRequest || !failure.Code.IsDatabaseReceiptRefusal() {
		t.Fatalf("dropped-table fork check: %d %s", got.Code, got.Body.String())
	}

	// Canceling the worker before checking a fork settles instead of leaving
	// the request unconfirmed forever.
	testutil.FailErr(t, "cancel worker", e.queue.Cancel(ctx, taskID, nil))
	got = sendDatabaseRequest(t, ctx, e, route, databaseRequest{body: forkCheck})
	failure = wire.ErrorResponse{}
	testutil.FailErr(t, "decode gone-worker check", json.Unmarshal(got.Body.Bytes(), &failure))
	if got.Code != http.StatusBadRequest || !failure.Code.IsDatabaseReceiptRefusal() {
		t.Fatalf("gone-worker fork check: %d %s", got.Code, got.Body.String())
	}
	if failure.Details["field"] != "owner" {
		t.Errorf("gone-worker fork check details = %+v, want field=owner", failure.Details)
	}
}
