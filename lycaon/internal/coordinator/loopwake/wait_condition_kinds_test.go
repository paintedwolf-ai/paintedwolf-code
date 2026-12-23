package loopwake

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/watchkindtest"
	"github.com/lycaon/lycaon/internal/watchkind"
)

func TestWaitConditionShapeFollowsTheDeclaredArguments(t *testing.T) {
	var arguments []string
	for _, name := range watchkindtest.Names(t) {
		k, _ := watchkind.Lookup(name)
		arguments = append(arguments, k.Arguments...)
	}
	arguments = append(arguments, "kind")
	for _, name := range watchkindtest.WaitKinds(t) {
		k, _ := watchkind.Lookup(name)
		for _, arg := range arguments {
			err := validateConditionShape(WaitTrigger(name), map[string]any{arg: true})
			if want := arg == "kind" || slices.Contains(k.Arguments, arg); (err == nil) != want {
				t.Errorf("wait %s accepts %s = %v, declared %v", name, arg, err == nil, want)
			}
		}
	}
}
