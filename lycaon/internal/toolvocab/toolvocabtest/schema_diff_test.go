package toolvocabtest_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
)

func TestSchemaDiffCoversAllDynamicProjections(t *testing.T) {
	idx, err := toolvocabtest.DiscoverPrunableSchemaIndex(t.Context(), nil)
	testutil.FailErr(t, "discover prunable schema index", err)

	wantCommandTop := []string{
		"capability_request",
		"secret_use",
		"snapshot_capture",
		"socks_proxy",
		"terminal_capture",
	}
	for _, field := range wantCommandTop {
		if !idx.IsPrunablePath("command", field) {
			t.Fatalf("expected command.%s to be discovered as prunable, got %v", field, idx.PrunablePaths("command"))
		}
		if !slices.Contains(idx.PrunableOwners(field), "command") {
			t.Fatalf("expected command in PrunableOwners(%q), got %v", field, idx.PrunableOwners(field))
		}
	}
	for _, nested := range []string{
		"capability_request.host_resources",
		"capability_request.local_listen",
		"capability_request.loopback_connect",
		"capability_request.write_root",
		"secret_use.services",
		"snapshot_capture.env_var",
		"terminal_capture.winsize.cols",
	} {
		if !idx.IsPrunablePath("command", nested) {
			t.Fatalf("expected nested command.%s to be discovered as prunable", nested)
		}
	}
	if idx.IsPrunablePath("command", "command") || idx.IsPrunablePath("command", "cwd") {
		t.Fatalf("core command fields must not be marked prunable: %v", idx.PrunablePaths("command"))
	}
}
