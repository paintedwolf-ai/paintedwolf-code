package trainingcapture

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestUtilityHealthContainsOnlyProtocolFacts(t *testing.T) {
	root := t.TempDir()
	configure(t, root)
	for _, err := range []error{nil, errors.New("private diagnostic"), &failure.ProviderOutputTruncatedError{FinishReason: "length"}} {
		ObserveUtility(t.Context(), "compaction", err)
	}
	paths, err := filepath.Glob(filepath.Join(root, "health", "*.json"))
	testutil.FailErr(t, "list health records", err)
	wantBaseKeys := []string{"decided_at", "epoch", "purpose", "schema", "success"}
	wantTruncatedKeys := []string{"decided_at", "epoch", "finish_reason", "purpose", "schema", "success"}
	var success, failedPlain, truncated int
	for _, path := range paths {
		body, err := os.ReadFile(path)
		testutil.FailErr(t, "read health record", err)
		if strings.Contains(string(body), "private diagnostic") {
			t.Fatalf("health record leaked private error text: %s", body)
		}
		var raw map[string]any
		testutil.FailErr(t, "decode raw health record", json.Unmarshal(body, &raw))
		keys := make([]string, 0, len(raw))
		for k := range raw {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		var health UtilityHealth
		testutil.FailErr(t, "decode health record", json.Unmarshal(body, &health))
		switch {
		case health.Success:
			success++
			if !slices.Equal(keys, wantBaseKeys) {
				t.Fatalf("success health keys = %v, want %v", keys, wantBaseKeys)
			}
		case health.FinishReason == "length":
			truncated++
			if !slices.Equal(keys, wantTruncatedKeys) {
				t.Fatalf("truncated health keys = %v, want %v", keys, wantTruncatedKeys)
			}
		default:
			failedPlain++
			if !slices.Equal(keys, wantBaseKeys) {
				t.Fatalf("failed health keys = %v, want %v", keys, wantBaseKeys)
			}
		}
		if health.Schema != "pw-training-health/1" || health.Epoch != "fixture" || health.Purpose != "compaction" || health.DecidedAt == "" {
			t.Fatalf("health = %+v", health)
		}
	}
	if len(paths) != 3 || success != 1 || failedPlain != 1 || truncated != 1 {
		t.Fatalf("records=%d success=%d failedPlain=%d truncated=%d", len(paths), success, failedPlain, truncated)
	}
}
