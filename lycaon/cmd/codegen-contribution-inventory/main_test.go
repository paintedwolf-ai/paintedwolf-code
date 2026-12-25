package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestNativeHandlersAndFrameFollowCompiledContributionsTogether(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "lycaon")
	commands := filepath.Join(root, packContributionsRel, "commands")
	testutil.FailErr(t, "create pack", os.MkdirAll(commands, 0o750))
	for _, path := range generatedRel {
		testutil.FailErr(t, "create output directory", os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o750))
	}
	write := func(name, handler string) {
		t.Helper()
		unit := "id: " + stockPackID + ":" + name + "\ntitle: " + name + "\nicon: surface\nscope: global\naction:\n  kind: native_ui\n  handler: " + handler + "\n"
		testutil.FailErr(t, "write command", os.WriteFile(filepath.Join(commands, name+".yaml"), []byte(unit), 0o600))
	}
	write("second", "app.second")
	write("first", "app.first")
	testutil.FailErr(t, "generate inventory", run(root, false))
	testutil.FailErr(t, "check inventory", run(root, true))
	before := map[string][]byte{}
	for key, path := range generatedRel {
		body, err := os.ReadFile(filepath.Join(root, path))
		testutil.FailErr(t, "read output", err)
		before[key] = body
	}
	write("first", "app.replaced")
	if err := run(root, true); err == nil {
		t.Fatal("stale handler inventory accepted")
	}
	for key, path := range generatedRel {
		body, err := os.ReadFile(filepath.Join(root, path))
		testutil.FailErr(t, "read checked output", err)
		if !bytes.Equal(body, before[key]) {
			t.Errorf("checking changed %s", key)
		}
	}
	testutil.FailErr(t, "regenerate", run(root, false))
	testutil.FailErr(t, "recheck", run(root, true))
	for key, path := range generatedRel {
		body, err := os.ReadFile(filepath.Join(root, path))
		testutil.FailErr(t, "read regenerated output", err)
		if bytes.Equal(body, before[key]) {
			t.Errorf("updated handler missing in %s", key)
		}
	}
}
