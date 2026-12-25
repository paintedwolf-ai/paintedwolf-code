package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

func TestRunWritesAndChecksTSAlone(t *testing.T) {
	dir := t.TempDir()
	tsPath := filepath.Join(dir, "host-markers.generated.ts")

	testutil.FailErr(t, "generate ts alone", run([]string{"--out-ts", tsPath}))

	tsBytes, err := os.ReadFile(tsPath)
	testutil.FailErr(t, "read generated ts", err)
	tsBody := string(tsBytes)
	for _, marker := range hostmarker.All() {
		want := "export const " + marker.Name + " = " + strconv.Quote(marker.Value) + ";"
		if !strings.Contains(tsBody, want) {
			t.Fatalf("generated TypeScript missing %q", want)
		}
	}
	for _, status := range workercompletion.LegStatuses() {
		if !strings.Contains(tsBody, strconv.Quote(status)) {
			t.Fatalf("generated TypeScript missing worker status %q", status)
		}
	}

	testutil.FailErr(t, "check ts alone", run([]string{"--check", "--out-ts", tsPath}))
}

func TestRunWritesAndChecksTSWithOverlayYAML(t *testing.T) {
	dir := t.TempDir()
	tsPath := filepath.Join(dir, "host-markers.generated.ts")
	overlayPath := filepath.Join(dir, "overlay-dir.generated.yaml")

	testutil.FailErr(t, "generate outputs", run([]string{"--out-ts", tsPath, "--out-overlay-dir", overlayPath}))

	overlayBytes, err := os.ReadFile(overlayPath)
	testutil.FailErr(t, "read generated overlay yaml", err)
	var parsed struct {
		OverlayDir string `yaml:"overlay_dir"`
	}
	testutil.FailErr(t, "parse generated overlay yaml", yaml.Unmarshal(overlayBytes, &parsed))
	if parsed.OverlayDir != settingsoverlay.DirName() {
		t.Fatalf("parsed overlay_dir = %q, want %q", parsed.OverlayDir, settingsoverlay.DirName())
	}

	testutil.FailErr(t, "check fresh outputs", run([]string{"--check", "--out-ts", tsPath, "--out-overlay-dir", overlayPath}))

	staleContent := "overlay_dir: \".stale\"\n"
	testutil.FailErr(t, "mutate overlay yaml", os.WriteFile(overlayPath, []byte(staleContent), 0o600))
	if err := run([]string{"--check", "--out-ts", tsPath, "--out-overlay-dir", overlayPath}); err == nil || !strings.Contains(err.Error(), "is stale") {
		t.Fatalf("expected stale error for modified overlay yaml, got %v", err)
	}
	afterStale, err := os.ReadFile(overlayPath)
	testutil.FailErr(t, "read overlay yaml after stale check", err)
	if string(afterStale) != staleContent {
		t.Fatalf("check mutated stale overlay yaml: got %q, want %q", string(afterStale), staleContent)
	}

	testutil.FailErr(t, "remove overlay yaml", os.Remove(overlayPath))
	if err := run([]string{"--check", "--out-ts", tsPath, "--out-overlay-dir", overlayPath}); err == nil || !strings.Contains(err.Error(), "is stale") {
		t.Fatalf("expected stale error for missing overlay yaml, got %v", err)
	}
	if _, err := os.Stat(overlayPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("check recreated missing overlay yaml: stat err = %v", err)
	}
}

func TestRunErrorCases(t *testing.T) {
	dir := t.TempDir()
	helpOut := filepath.Join(dir, "should-not-write.ts")
	testutil.FailErr(t, "help flag exits cleanly", run([]string{"--help", "--out-ts", helpOut}))
	if _, err := os.Stat(helpOut); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("--help should not write outputs, stat err = %v", err)
	}
	if err := run([]string{}); err == nil || !strings.Contains(err.Error(), "--out-ts is required") {
		t.Fatalf("expected missing --out-ts error, got %v", err)
	}
	if err := run([]string{"--unknown-flag"}); err == nil {
		t.Fatal("expected flag parse error for unknown flag")
	}
	if err := run([]string{"--out-ts", dir}); err == nil {
		t.Fatal("expected write error when --out-ts points to a directory")
	}
}

func TestMarkerCheckDetectsReorderedAnswersAndSectionsWithoutPublishing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "markers.ts")
	answers, sections := hostmarker.CompareLabels(), hostmarker.WorkerSummaryLabels()
	if publish(path, "", true, answers, sections) == nil {
		t.Fatal("accepted a missing projection")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("check created a projection: %v", err)
	}
	testutil.FailErr(t, "publish", publish(path, "", false, answers, sections))
	testutil.FailErr(t, "check", publish(path, "", true, answers, sections))
	original, err := os.ReadFile(path)
	testutil.FailErr(t, "read projection", err)
	for _, labels := range [][]string{answers, sections} {
		slices.Reverse(labels)
		if publish(path, "", true, answers, sections) == nil {
			t.Fatal("check accepted a changed label order")
		}
		after, err := os.ReadFile(path)
		testutil.FailErr(t, "read after check", err)
		if !bytes.Equal(after, original) {
			t.Fatal("check modified the published projection")
		}
		testutil.FailErr(t, "publish change", publish(path, "", false, answers, sections))
		testutil.FailErr(t, "check change", publish(path, "", true, answers, sections))
		slices.Reverse(labels)
		testutil.FailErr(t, "restore projection", publish(path, "", false, answers, sections))
	}
}
