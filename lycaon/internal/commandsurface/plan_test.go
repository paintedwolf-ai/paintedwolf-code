package commandsurface_test

import (
	"maps"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestParsePlanNeverMutatesArguments(t *testing.T) {
	args := map[string]any{"command": "go test ./... > out.log 2> err.log && sort < in.txt", "cwd": "pkg"}
	before := maps.Clone(args)
	for range 2 {
		plan, err := commandsurface.ParsePlan(args)
		testutil.FailErr(t, "parse", err)
		if !reflect.DeepEqual(plan.WritePaths(), []string{"pkg/out.log", "pkg/err.log"}) {
			t.Fatalf("write paths = %q", plan.WritePaths())
		}
		if !reflect.DeepEqual(plan.ReadPaths(), []string{"pkg/in.txt"}) {
			t.Fatalf("read paths = %q", plan.ReadPaths())
		}
	}
	if !reflect.DeepEqual(args, before) {
		t.Fatalf("parsing changed the arguments: %#v", args)
	}
}
