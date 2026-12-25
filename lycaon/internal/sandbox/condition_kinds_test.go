package sandbox

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/watchkindtest"
	"github.com/lycaon/lycaon/internal/watchkind"
)

func TestProfileConditionsFollowTheDeclaredKinds(t *testing.T) {
	tools := map[string]bool{"wait": true, "watch": true}
	for _, name := range append(watchkindtest.Names(t), "undeclared_kind") {
		k, _ := watchkind.Lookup(name)
		if err := validateWaitConditions("p", tools, []string{name}); (err == nil) != k.Wait {
			t.Errorf("%s: wait profile accepted %v, wait schema enumerates %v", name, err == nil, k.Wait)
		}
		if err := validateWatchConditions("p", tools, []string{name}); (err == nil) != k.Watch {
			t.Errorf("%s: watch profile accepted %v, watch schema enumerates %v", name, err == nil, k.Watch)
		}
	}
}
