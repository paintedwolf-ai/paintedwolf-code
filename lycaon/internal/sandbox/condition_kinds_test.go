package sandbox

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/watchkindtest"
	"github.com/lycaon/lycaon/internal/watchkind"
)

func TestProfileConditionsFollowTheDeclaredKinds(t *testing.T) {
	tools := map[string]bool{"wait": true, "watch": true}
	for _, name := range append(watchkindtest.Names(t), "undeclared_kind") {
		k, _ := watchkind.Lookup(name)
		if _, err := validateWaitConditions("p", tools, []string{name}); (err == nil) != k.Wait {
			t.Errorf("%s: wait profile accepted %v, wait schema enumerates %v", name, err == nil, k.Wait)
		}
		if _, err := validateWatchConditions("p", tools, []string{name}); (err == nil) != k.Watch {
			t.Errorf("%s: watch profile accepted %v, watch schema enumerates %v", name, err == nil, k.Watch)
		}
	}
}

func TestParseToolProfileStoresTrimmedWaitAndWatchConditions(t *testing.T) {
	var waitKind, watchKind string
	for _, name := range watchkindtest.Names(t) {
		k, ok := watchkind.Lookup(name)
		if !ok {
			continue
		}
		if waitKind == "" && k.Wait {
			waitKind = name
		}
		if watchKind == "" && k.Watch {
			watchKind = name
		}
	}
	if waitKind == "" || watchKind == "" {
		t.Fatalf("expected declared wait (%q) and watch (%q) kinds", waitKind, watchKind)
	}
	raw := []byte(fmt.Sprintf(`id: padded_conditions
tools:
  wait: true
  watch: true
wait_conditions:
  - "  %s  "
watch_conditions:
  - "  %s  "
`, waitKind, watchKind))
	prof, err := ParseToolProfile(raw, PathScopeRegistry{})
	testutil.FailErr(t, "ParseToolProfile with padded conditions", err)
	if len(prof.WaitConditions) != 1 || prof.WaitConditions[0] != waitKind {
		t.Fatalf("WaitConditions = %q, want [%q]", prof.WaitConditions, waitKind)
	}
	if len(prof.WatchConditions) != 1 || prof.WatchConditions[0] != watchKind {
		t.Fatalf("WatchConditions = %q, want [%q]", prof.WatchConditions, watchKind)
	}
}
