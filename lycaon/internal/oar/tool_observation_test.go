package oar

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProf9ConcurrentAdmissionUsesOneOrderedHistory(t *testing.T) {
	l := testLoader(t)
	rule, _, err := l.parseRule("ONCE", ruleDoc(t, map[string]any{
		"id": "ONCE", "flow": []any{"read"}, "when": "true",
	}))
	testutil.FailErr(t, "load activity rule", err)
	store := NewCounterStore()
	pipeline := NewGuardPipeline(NewRuleSet([]*Rule{rule}), l, store)
	for _, anchor := range []string{AnchorToolPreInvoke, AnchorToolHandler, AnchorToolPost, AnchorToolRejected} {
		pipeline.EnableAnchor(anchor)
	}
	var admitted atomic.Int64
	var callers sync.WaitGroup
	for range 32 {
		callers.Add(1)
		go func() {
			defer callers.Done()
			gc := NewGuardContext()
			gc.Session.SessionID = "session"
			gc.ObserveToolCall("read", nil)
			result, err := pipeline.EvaluateBlock(t.Context(), AnchorToolPreInvoke, gc)
			if err != nil {
				t.Errorf("evaluate admission: %v", err)
				return
			}
			if result.Decision == nil {
				admitted.Add(1)
			}
		}()
	}
	callers.Wait()
	if admitted.Load() != 1 || len(store.history["session"]) != 1 {
		t.Fatalf("[OAR-FACT-10] admitted=%d history=%v", admitted.Load(), store.history["session"])
	}
	for _, anchor := range []string{AnchorToolHandler, AnchorToolPost, AnchorToolRejected} {
		gc := NewGuardContext()
		gc.Session.SessionID = "session"
		gc.ObserveToolCall("another", nil)
		_, err := pipeline.EvaluateBlock(t.Context(), anchor, gc)
		testutil.FailErr(t, "evaluate later boundary", err)
	}
	if len(store.history["session"]) != 1 || store.history["session"][0] != "read" {
		t.Fatalf("[OAR-FACT-10] later boundary changed history: %v", store.history)
	}
	store.ForgetSession("session")
	if len(store.occurrences) != 0 || len(store.history) != 0 || len(store.data) != 0 {
		t.Fatalf("[OAR-FIRE-4] closed session retained state: %#v", store)
	}
	gc := NewGuardContext()
	gc.Session.SessionID = "another session"
	gc.ObserveToolCall("read", nil)
	result, err := pipeline.EvaluateBlock(t.Context(), AnchorToolPreInvoke, gc)
	testutil.FailErr(t, "evaluate separate session", err)
	if result.Decision != nil {
		t.Fatalf("[OAR-FIRE-4] activity crossed sessions: %#v", result.Decision)
	}
}

func TestProgramInvocationAndGuestOccurrenceAreIndependent(t *testing.T) {
	for _, tc := range []struct {
		tool    string
		program bool
		guest   bool
	}{
		{"command", true, true},
		{"command", true, false},
		{"verify", true, false},
		{"read", false, false},
	} {
		gc := NewGuardContext()
		gc.ObserveToolCall(tc.tool, nil)
		gc.DeriveToolClassFacts()
		gc.ObservationData = map[string]any{
			"tool": "child", "tool_is_program": !tc.program, "python_guest": tc.guest, "command_execution": "partial",
		}
		facts := activation(gc)
		if facts["paintedwolf.tool_is_program"] != tc.program ||
			facts["paintedwolf.command_surface"] != (tc.tool == "command") ||
			facts["paintedwolf.python_guest"] != tc.guest ||
			facts["paintedwolf.execution_outcome"] != "partial" {
			t.Errorf("wrong recovery facts for %+v: %v", tc, facts)
		}
	}
}
