package toolschema_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestConditionKindsRefuseIncoherentDeclarations(t *testing.T) {
	kinds, err := toolschema.LoadConditionKinds()
	testutil.FailErr(t, "load shipped kinds", err)
	if len(kinds) == 0 {
		t.Fatal("no condition kinds are declared")
	}
	for name, body := range map[string]string{
		"unnamed":                   "kinds: [{watch: true}]",
		"twice":                     "kinds: [{name: a, watch: true}, {name: a, wait: true}]",
		"neither watch nor wait":    "kinds: [{name: a}]",
		"both one-shot forms":       "kinds: [{name: a, watch: true, arguments: [at], one_shot: true, one_shot_with: at}]",
		"one-shot without argument": "kinds: [{name: a, watch: true, one_shot_with: at}]",
		"source without root":       "kinds: [{name: a, watch: true, source_backed: true}]",
		"scheduled, not standing":   "kinds: [{name: a, watch: true, scheduled: true}]",
		"decision, no snapshot":     "kinds: [{name: a, watch: true, worker_decision: true}]",
		"unknown property":          "kinds: [{name: a, watch: true, other: true}]",
	} {
		if _, err := toolschema.ParseConditionKinds([]byte(body)); err == nil {
			t.Errorf("%s: declaration was accepted", name)
		}
	}
}
