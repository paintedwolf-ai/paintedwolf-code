//go:build paintedwolf_release

package bundled_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/scan/bundled"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReleaseRejectsExplicitOpenGrepCandidate(t *testing.T) {
	f := newCandidateFixture(t)

	// Baseline without the candidate override loads the shipping manifest cleanly.
	t.Setenv(bundled.EnvOpenGrepCandidate, "")
	manifest, err := bundled.LoadManifest()
	testutil.FailErr(t, "load shipping manifest", err)
	if manifest == nil || manifest.OpenGrep.Version == "" {
		t.Fatalf("shipping manifest = %+v, want populated version", manifest)
	}

	// Setting a valid local candidate directory in a release build must fail with the release-build refusal.
	t.Setenv(bundled.EnvOpenGrepCandidate, f.directory)
	_, err = bundled.LoadManifest()
	if err == nil {
		t.Fatal("release build accepted an otherwise valid local candidate")
	}
	wantErr := bundled.EnvOpenGrepCandidate + " is unavailable in release builds"
	if !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("release candidate error = %q, want substring %q", err.Error(), wantErr)
	}
}
