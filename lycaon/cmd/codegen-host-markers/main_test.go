package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMarkerCheckDetectsReorderedAnswersAndSectionsWithoutPublishing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "markers.ts")
	answers, sections := hostmarker.CompareLabels(), hostmarker.WorkerSummaryLabels()
	if publish(path, true, answers, sections) == nil {
		t.Fatal("accepted a missing projection")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("check created a projection: %v", err)
	}
	testutil.FailErr(t, "publish", publish(path, false, answers, sections))
	testutil.FailErr(t, "check", publish(path, true, answers, sections))
	original, err := os.ReadFile(path)
	testutil.FailErr(t, "read projection", err)
	for _, labels := range [][]string{answers, sections} {
		slices.Reverse(labels)
		if publish(path, true, answers, sections) == nil {
			t.Fatal("check accepted a changed label order")
		}
		after, err := os.ReadFile(path)
		testutil.FailErr(t, "read after check", err)
		if !bytes.Equal(after, original) {
			t.Fatal("check modified the published projection")
		}
		testutil.FailErr(t, "publish change", publish(path, false, answers, sections))
		testutil.FailErr(t, "check change", publish(path, true, answers, sections))
		slices.Reverse(labels)
		testutil.FailErr(t, "restore projection", publish(path, false, answers, sections))
	}
}
