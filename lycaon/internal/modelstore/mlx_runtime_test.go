package modelstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMLXRuntimeMarkersWaitForExplicitRecovery(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := New(dir, nil)
	modelID := strings.Repeat("a", 64)
	otherID := strings.Repeat("b", 64)

	active, err := store.BeginMLXRuntime(modelID, false)
	testutil.FailErr(t, "begin MLX runtime", err)
	if concurrent, err := store.BeginMLXRuntime(otherID, true); err == nil {
		_ = concurrent.Close()
		t.Fatal("explicit recovery started while a runtime was active")
	}
	testutil.FailErr(t, "record ordinary runtime exit", active.Close())
	if interrupted, err := store.InterruptedMLXRuntime(modelID); interrupted || err != nil {
		t.Fatalf("ordinary process exit left a pending attempt: %v, %v", interrupted, err)
	}

	marker, err := mlxRuntimeMarker(modelID)
	testutil.FailErr(t, "identify runtime marker", err)
	testutil.FailErr(t, "record a marker left behind by a stopped host", os.WriteFile(filepath.Join(dir, marker), nil, 0o600))
	reopened := New(dir, nil)
	if interrupted, err := reopened.InterruptedMLXRuntime(modelID); !interrupted || err != nil {
		t.Fatalf("reopened profile did not report the pending attempt: %v, %v", interrupted, err)
	}
	if attempt, err := reopened.BeginMLXRuntime(modelID, false); !errors.Is(err, ErrInterruptedMLXRuntime) {
		if attempt != nil {
			_ = attempt.Close()
		}
		t.Fatalf("automatic admission after interrupted run: %v", err)
	}

	unrelated, err := reopened.BeginMLXRuntime(otherID, false)
	testutil.FailErr(t, "begin another model revision", err)
	testutil.FailErr(t, "finish the unrelated revision", unrelated.Close())
	recovered, err := reopened.BeginMLXRuntime(modelID, true)
	testutil.FailErr(t, "retry an interrupted revision explicitly", err)
	testutil.FailErr(t, "finish the recovered runtime", recovered.Close())
	if interrupted, err := store.InterruptedMLXRuntime(modelID); interrupted || err != nil {
		t.Fatalf("clean recovery left a pending attempt: %v, %v", interrupted, err)
	}
}
