package workerexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The turn of a worker found by its ID needs no second read to know its chat.
func TestAFoundWorkerBringsItsChat(t *testing.T) {
	child := &api.Session{ID: "child", ParentSessionID: "parent", RootSessionID: "chat"}
	gate := lifecycle.New(sessionMap{})
	svc := New(sessionMap{"child": child}, nil, nil, gate, nil, fixedLimits{}, nil, PeerServices{})
	_, err := svc.SessionByID(t.Context(), "child")
	testutil.FailErr(t, "find the worker", err)
	token, err := gate.Capture(t.Context(), "child")
	testutil.FailErr(t, "begin its turn", err)
	gate.Begin("chat")
	if gate.MayDrain(token) {
		t.Fatal("the worker's turn does not belong to its chat")
	}
}
