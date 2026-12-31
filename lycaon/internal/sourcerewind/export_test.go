package sourcerewind

import "github.com/lycaon/lycaon/internal/sourceeffect"

func SetTestHookBetweenWrites(fn func()) func() {
	prev := testHookBetweenWrites
	testHookBetweenWrites = fn
	return func() { testHookBetweenWrites = prev }
}

func SetTestHookBeforeRemoveCommit(fn func() error) func() {
	prev := testHookBeforeRemoveCommit
	testHookBeforeRemoveCommit = fn
	return func() { testHookBeforeRemoveCommit = prev }
}

func BuildFileEffectForTest(o *Operation, index int, reverse bool, stepAttempt int) (sourceeffect.Plan, error) {
	return buildFileEffect(o, index, reverse, stepAttempt)
}
