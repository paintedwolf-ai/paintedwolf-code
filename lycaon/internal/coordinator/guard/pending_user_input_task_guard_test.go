package guard_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestObserveTaskWhilePendingUserInput(t *testing.T) {
	sess := &api.Session{ID: "s1"}

	gc := oar.NewGuardContext()
	guard.ObserveTaskWhilePendingUserInput(sess, surface.ImplementSessionState{}, "workers.insert", gc)
	if observeHasCode(t, gc, policycode.PendingUserInputTaskForbidden.String()) {
		t.Fatal("a worker must be allowed to start when PendingUserInput is false")
	}

	gc = oar.NewGuardContext()
	guard.ObserveTaskWhilePendingUserInput(
		sess,
		surface.ImplementSessionState{PendingUserInput: true},
		"command",
		gc,
	)
	if observeHasCode(t, gc, policycode.PendingUserInputTaskForbidden.String()) {
		t.Fatal("command must not trip the pending-user-input task guard")
	}

	gc = oar.NewGuardContext()
	guard.ObserveTaskWhilePendingUserInput(
		&api.Session{ID: "child", ParentSessionID: "s1"},
		surface.ImplementSessionState{PendingUserInput: true},
		"workers.insert",
		gc,
	)
	if observeHasCode(t, gc, policycode.PendingUserInputTaskForbidden.String()) {
		t.Fatal("worker child sessions must not trip coordinator task guards")
	}

	gc = oar.NewGuardContext()
	guard.ObserveTaskWhilePendingUserInput(
		sess,
		surface.ImplementSessionState{PendingUserInput: true},
		"workers.insert",
		gc,
	)
	if !observeHasCode(t, gc, policycode.PendingUserInputTaskForbidden.String()) {
		t.Fatalf("want %s in %v", policycode.PendingUserInputTaskForbidden, gc.Invocation.ArgValidationErrors)
	}
}
