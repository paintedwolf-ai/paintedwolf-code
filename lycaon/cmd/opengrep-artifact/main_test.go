package main

import (
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/scan/bundled"
)

func TestCandidateRejectsExecutableAndDigestOverrides(t *testing.T) {
	cases := []struct {
		name string
		opts options
		args []string
	}{
		{
			name: "verify explicit executable",
			opts: options{mode: "verify", executable: "/other/opengrep"},
			args: []string{"-mode", "verify", "-executable", "/other/opengrep"},
		},
		{
			name: "verify explicit executable and digest",
			opts: options{mode: "verify", executable: "/other/opengrep", digest: "other-digest"},
			args: []string{"-mode", "verify", "-executable", "/other/opengrep", "-sha256", "other-digest"},
		},
		{
			name: "resolve explicit executable",
			opts: options{mode: "resolve", executable: "/other/opengrep"},
			args: []string{"-mode", "resolve", "-executable", "/other/opengrep"},
		},
		{
			name: "resolve explicit executable and digest",
			opts: options{mode: "resolve", executable: "/other/opengrep", digest: "other-digest"},
			args: []string{"-mode", "resolve", "-executable", "/other/opengrep", "-sha256", "other-digest"},
		},
		{
			name: "stage root with artifact directory",
			opts: options{mode: "stage", root: "/stage", directory: "/artifact"},
			args: []string{"-mode", "stage", "-root", "/stage", "-artifact-directory", "/artifact"},
		},
		{
			name: "identity with artifact directory",
			opts: options{mode: "identity", directory: "/artifact"},
			args: []string{"-mode", "identity", "-artifact-directory", "/artifact"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(bundled.EnvOpenGrepCandidate, "")
			if err := tc.opts.validate(); err != nil {
				t.Fatalf("control without candidate failed validate: %v", err)
			}

			t.Setenv(bundled.EnvOpenGrepCandidate, t.TempDir())
			if err := tc.opts.validate(); err == nil || !strings.Contains(err.Error(), bundled.EnvOpenGrepCandidate) {
				t.Fatalf("validate with candidate = %v, want rejection naming %s", err, bundled.EnvOpenGrepCandidate)
			}

			previousFlags, previousArgs := flag.CommandLine, os.Args
			t.Cleanup(func() { flag.CommandLine, os.Args = previousFlags, previousArgs })
			flag.CommandLine = flag.NewFlagSet("opengrep-artifact", flag.ContinueOnError)
			os.Args = append([]string{"opengrep-artifact"}, tc.args...)
			if _, err := run(); err == nil || !strings.Contains(err.Error(), bundled.EnvOpenGrepCandidate) {
				t.Fatalf("run() with candidate = %v, want rejection naming %s", err, bundled.EnvOpenGrepCandidate)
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
