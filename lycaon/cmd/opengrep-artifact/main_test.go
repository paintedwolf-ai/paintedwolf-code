package main

import (
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/scan/bundled"
)

func TestCandidateRejectsExecutableAndDigestOverrides(t *testing.T) {
	candidateDir := t.TempDir()

	// Permitted candidate modes must still validate when the candidate env is set.
	for name, opts := range map[string]options{
		"stage root":   {mode: "stage", root: "/stage"},
		"verify root":  {mode: "verify", root: "/stage"},
		"resolve root": {mode: "resolve", root: "/stage"},
	} {
		t.Run("permitted/"+name, func(t *testing.T) {
			t.Setenv(bundled.EnvOpenGrepCandidate, candidateDir)
			if err := opts.validate(); err != nil {
				t.Fatalf("permitted candidate command rejected: %v", err)
			}
		})
	}

	// Each case is valid without the candidate env and rejected only when it is set.
	// A digest override is never valid on its own (it requires -executable), so it is paired with executable.
	conflicts := map[string]options{
		"stage with artifact directory": {mode: "stage", root: "/stage", directory: "/artifact"},
		"identity":                      {mode: "identity", directory: "/artifact"},
	}
	if configdir.IsDevelopmentBuild() {
		conflicts["verify with explicit executable"] = options{mode: "verify", executable: "/other/opengrep"}
		conflicts["resolve with explicit executable and digest"] = options{mode: "resolve", executable: "/other/opengrep", digest: "other-digest"}
	}
	for name, opts := range conflicts {
		t.Run("conflict/"+name, func(t *testing.T) {
			t.Setenv(bundled.EnvOpenGrepCandidate, "")
			if err := opts.validate(); err != nil {
				t.Fatalf("baseline without candidate must validate: %v", err)
			}
			t.Setenv(bundled.EnvOpenGrepCandidate, candidateDir)
			err := opts.validate()
			if err == nil || !strings.Contains(err.Error(), bundled.EnvOpenGrepCandidate) {
				t.Fatalf("candidate conflict = %v, want error mentioning %s", err, bundled.EnvOpenGrepCandidate)
			}
		})
	}
}

func TestArtifactModesKeepBuildAndRuntimeAuthoritySeparate(t *testing.T) {
	t.Setenv(bundled.EnvOpenGrepCandidate, "")
	for name, opts := range map[string]options{
		"identity missing directory":    {mode: "identity"},
		"identity with stage root":      {mode: "identity", directory: "/artifact", root: "/stage"},
		"verify self declared identity": {mode: "verify", root: "/stage", directory: "/artifact"},
		"stage explicit executable":     {mode: "stage", executable: "/other", digest: "hash"},
		"digest without executable":     {mode: "resolve", root: "/stage", digest: "hash"},
		"unknown mode":                  {mode: "download", root: "/stage"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := opts.validate(); err == nil {
				t.Fatal("ambiguous artifact authority accepted")
			}
		})
	}
}

func TestReleaseCommandsRequireExplicitAuthority(t *testing.T) {
	t.Setenv(bundled.EnvOpenGrepCandidate, "")
	for name, opts := range map[string]options{
		"fetch":          {mode: "fetch", cacheRoot: "/cache"},
		"offline import": {mode: "fetch", cacheRoot: "/cache", archive: "/release.tar.gz", offline: true},
		"select":         {mode: "select", cacheRoot: "/cache", releaseManifest: "https://example.invalid/release.json", manifestOutput: "/manifest.yaml", tag: "v1.30.0+paintedwolf.33", expectedCommit: strings.Repeat("a", 40)},
	} {
		t.Run(name, func(t *testing.T) {
			if err := opts.validate(); err != nil {
				t.Fatalf("valid release command: %v", err)
			}
		})
	}
	for name, opts := range map[string]options{
		"select no expected commit":       {mode: "select", cacheRoot: "/cache", releaseManifest: "/descriptor", manifestOutput: "/manifest", tag: "v1.30.0+paintedwolf.33"},
		"select no tag":                   {mode: "select", cacheRoot: "/cache", releaseManifest: "/descriptor", manifestOutput: "/manifest", expectedCommit: strings.Repeat("a", 40)},
		"offline authenticated selection": {mode: "select", cacheRoot: "/cache", releaseManifest: "/descriptor", manifestOutput: "/manifest", tag: "v1.30.0+paintedwolf.33", expectedCommit: strings.Repeat("a", 40), offline: true},
		"no cache":                        {mode: "fetch"},
		"fetch override":                  {mode: "fetch", cacheRoot: "/cache", directory: "/artifact"},
		"fetch descriptor":                {mode: "fetch", cacheRoot: "/cache", releaseManifest: "/descriptor"},
		"select no descriptor":            {mode: "select", cacheRoot: "/cache", manifestOutput: "/manifest"},
		"select no output":                {mode: "select", cacheRoot: "/cache", releaseManifest: "/descriptor"},
		"select cross platform":           {mode: "select", cacheRoot: "/cache", releaseManifest: "/descriptor", manifestOutput: "/manifest", target: "aarch64-apple-darwin"},
		"offline remote descriptor":       {mode: "select", cacheRoot: "/cache", releaseManifest: "https://example.invalid/descriptor", manifestOutput: "/manifest", offline: true},
		"stage release options":           {mode: "stage", root: "/stage", cacheRoot: "/cache"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := opts.validate(); err == nil {
				t.Fatal("ambiguous release command accepted")
			}
		})
	}
	t.Setenv(bundled.EnvOpenGrepCandidate, "/candidate")
	if err := (options{mode: "fetch", cacheRoot: "/cache"}).validate(); err == nil {
		t.Fatal("candidate combined with pinned release fetch")
	}
}

func TestArtifactCLIRequiresConfinement(t *testing.T) {
	if os.Getenv("PW_ARTIFACT_POLICY_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestArtifactCLIRequiresConfinement$")
		cmd.Env = append(os.Environ(), "PW_ARTIFACT_POLICY_CHILD=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fresh CLI process: %v\n%s", err, output)
		}
		return
	}
	previousFlags, previousArgs := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = previousFlags, previousArgs })
	flag.CommandLine = flag.NewFlagSet("opengrep-artifact", flag.ContinueOnError)
	os.Args = []string{"opengrep-artifact", "-mode", "invalid"}
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	_, _ = run()
	if confine.Enforcing() != confine.Available() {
		t.Fatal("CLI did not require the actual available confinement boundary")
	}
	if err := confine.RequireApplied(false); err == nil {
		t.Fatal("CLI admitted a missing required boundary")
	}
	t.Setenv("LYCAON_SANDBOX", "off")
	if confine.Enforcing() {
		t.Fatal("explicitly disabled confinement was reported applied")
	}
}
