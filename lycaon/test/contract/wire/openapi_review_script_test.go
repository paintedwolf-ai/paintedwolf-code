package contract

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestOpenAPIReviewReport(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		stdout        string
		stderr        string
		toolStatus    int
		installStatus int
		missing       string
		wantStatus    int
	}{
		{name: "unchanged"},
		{name: "breaking changes", stdout: "error: endpoint removed\n"},
		{name: "invalid specification", stderr: "cannot parse specification\n", toolStatus: 2, wantStatus: 2},
		{name: "tool failure", stderr: "report unavailable\n", toolStatus: 7, wantStatus: 7},
		{name: "installation failure", installStatus: 37, wantStatus: 1},
		{name: "missing baseline", missing: "docs/openapi/baseline-bundle.yaml", wantStatus: 1},
		{name: "missing bundle", missing: "docs/openapi.yaml", wantStatus: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, paths, inputs := openAPIReviewFixture(t)
			if tc.missing != "" {
				contractcheck.FailErr(t, "remove report input", os.Remove(filepath.Join(root, tc.missing)))
			}
			stdout, stderr, status := runOpenAPIReview(t, root, paths,
				"REPORT_STDOUT="+tc.stdout, "REPORT_STDERR="+tc.stderr,
				"REPORT_STATUS="+strconv.Itoa(tc.toolStatus),
				"INSTALL_STATUS="+strconv.Itoa(tc.installStatus))
			if status != tc.wantStatus {
				t.Fatalf("report status = %d, want %d; stdout=%q stderr=%q", status, tc.wantStatus, stdout, stderr)
			}
			if !strings.HasSuffix(stdout, tc.stdout) || !strings.HasSuffix(stderr, tc.stderr) {
				t.Fatalf("tool output lost: stdout=%q stderr=%q", stdout, stderr)
			}
			if tc.missing != "" && !strings.Contains(stderr, tc.missing) {
				t.Errorf("missing input not identified: %q", stderr)
			}
			if tc.installStatus != 0 && !strings.Contains(stderr, "installation unavailable") {
				t.Errorf("installation diagnostic lost: %q", stderr)
			}
			installed, err := filepath.Glob(filepath.Join(paths.Bin, "tools", "*", "oasdiff"))
			contractcheck.FailErr(t, "find the installed tool", err)
			if (len(installed) == 1) != (tc.missing == "" && tc.installStatus == 0) {
				t.Errorf("installed tools after preparation: %v", installed)
			}
			if tc.missing == "" && tc.installStatus == 0 {
				reportDir := filepath.Join(paths.Artifacts, "ci", "compatibility")
				report, err := os.ReadFile(filepath.Join(reportDir, "openapi-changelog.txt"))
				contractcheck.FailErr(t, "read retained OpenAPI report", err)
				if string(report) != tc.stdout {
					t.Fatalf("retained report=%q, want %q", report, tc.stdout)
				}
				identity, err := os.ReadFile(filepath.Join(reportDir, "openapi-inputs.json"))
				contractcheck.FailErr(t, "read report identity", err)
				var record struct {
					SourceCommit string            `json:"source_commit"`
					Inputs       map[string]string `json:"inputs"`
				}
				contractcheck.FailErr(t, "decode report identity", json.Unmarshal(identity, &record))
				if record.SourceCommit != strings.Repeat("a", 40) {
					t.Fatalf("source identity=%+v", record)
				}
				for path, body := range inputs {
					sum := sha256.Sum256([]byte(body))
					if record.Inputs[path] != hex.EncodeToString(sum[:]) {
						t.Fatalf("input identity for %s=%+v", path, record)
					}
				}
			}
			for path, want := range inputs {
				got, err := os.ReadFile(filepath.Join(root, path))
				if path == tc.missing {
					if !os.IsNotExist(err) {
						t.Errorf("report recreated missing input %s: %v", path, err)
					}
					continue
				}
				contractcheck.FailErr(t, "read report input", err)
				if string(got) != want {
					t.Errorf("report modified %s", path)
				}
			}
		})
	}
}

func TestOpenAPIReviewReusesInstalledTool(t *testing.T) {
	t.Parallel()
	root, paths, _ := openAPIReviewFixture(t)
	for _, installStatus := range []string{"0", "37"} {
		stdout, stderr, status := runOpenAPIReview(t, root, paths, "INSTALL_STATUS="+installStatus)
		if status != 0 {
			t.Fatalf("cached report status = %d; stdout=%q stderr=%q", status, stdout, stderr)
		}
	}
}

func openAPIReviewFixture(t *testing.T) (string, contractcheck.ArtifactPaths, map[string]string) {
	t.Helper()
	scratch := t.TempDir()
	root := filepath.Join(scratch, "review checkout")
	paths := contractcheck.InstallArtifactPaths(t, root, filepath.Join(scratch, "user cache"))
	inputs := map[string]string{
		"docs/openapi.yaml":                 "current bundle\n",
		"docs/openapi/baseline-bundle.yaml": "previous bundle\n",
	}
	files := map[string]string{
		"scripts/diff-openapi.sh":       contractcheck.ReadRepoFile(t, contractcheck.RepoRoot(t), "scripts/diff-openapi.sh"),
		"scripts/analysis_tools.py":     contractcheck.ReadRepoFile(t, contractcheck.RepoRoot(t), "scripts/analysis_tools.py"),
		"scripts/ci_policy/__init__.py": "",
		"scripts/ci_policy/go_retry.py": contractcheck.ReadRepoFile(t, contractcheck.RepoRoot(t), "scripts/ci_policy/go_retry.py"),
		"lycaon/go.mod":                 "module fixture\n\ngo 1.26.0\n",
		"bin/git": `#!/bin/sh
case "$*" in
  'rev-parse HEAD') printf '%040d\n' 0 | tr 0 a ;;
  'show stable:docs/openapi.yaml') printf 'published stable bundle\n' ;;
  *) exit 2 ;;
esac
`,
		"bin/go": `#!/usr/bin/env bash
set -euo pipefail
if [[ "$1" == version ]]; then
  printf '%s: go1.26.0\n\tmod\tgithub.com/oasdiff/oasdiff\t%s\n' "$3" "$(sed -n 's/^OASDIFF_VERSION="\(.*\)"$/\1/p' "$(dirname "$0")/../scripts/diff-openapi.sh")"
  exit 0
fi
if [[ "${INSTALL_STATUS:-0}" != 0 ]]; then
  echo 'installation unavailable' >&2
  exit "$INSTALL_STATUS"
fi
[[ "$1" == install && "$2" == github.com/oasdiff/oasdiff@v* ]]
cp ../fixture-oasdiff "$GOBIN/oasdiff"
`,
		"fixture-oasdiff": `#!/usr/bin/env bash
set -euo pipefail
[[ "$#" == 5 && "$1" == changelog && "$2" == --level && "$3" == ERR && "$5" == docs/openapi.yaml ]]
[[ "$4" == docs/openapi/baseline-bundle.yaml || "$4" == "$PW_ARTIFACT_ROOT/ci/compatibility/openapi-baseline.yaml" ]]
printf '%s' "${REPORT_STDOUT:-}"
printf '%s' "${REPORT_STDERR:-}" >&2
exit "${REPORT_STATUS:-0}"
`,
	}
	for path, body := range inputs {
		files[path] = body
	}
	for path, body := range files {
		absolute := filepath.Join(root, path)
		contractcheck.FailErr(t, "create review fixture directory", os.MkdirAll(filepath.Dir(absolute), 0o700))
		contractcheck.FailErr(t, "write review fixture", os.WriteFile(absolute, []byte(body), 0o700))
	}
	return root, paths, inputs
}

func runOpenAPIReview(t *testing.T, root string, paths contractcheck.ArtifactPaths, env ...string) (string, string, int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(root, "scripts/diff-openapi.sh"))
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Env = append(cmd.Env, paths.Env()...)
	cmd.Env = append(cmd.Env, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	var exitErr *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exitErr) {
		contractcheck.FailErr(t, "run review script", err)
	}
	return stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()
}

func TestOpenAPIReviewUsesPinnedStableSource(t *testing.T) {
	root, paths, inputs := openAPIReviewFixture(t)
	for _, ref := range []string{"stable", "missing"} {
		cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(root, "scripts", "diff-openapi.sh"), "--baseline-ref", ref)
		cmd.Env = append(os.Environ(), "PATH="+filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
		cmd.Env = append(cmd.Env, paths.Env()...)
		out, err := cmd.CombinedOutput()
		if ref == "missing" {
			if err == nil {
				t.Fatalf("missing baseline passed: %s", out)
			}
			continue
		}
		if err != nil {
			t.Fatalf("pinned baseline: %v\n%s", err, out)
		}
		raw, err := os.ReadFile(filepath.Join(paths.Artifacts, "ci", "compatibility", "openapi-baseline.yaml"))
		contractcheck.FailErr(t, "read stable specification", err)
		if string(raw) != "published stable bundle\n" {
			t.Fatalf("baseline=%q", raw)
		}
		for rel, want := range inputs {
			got, err := os.ReadFile(filepath.Join(root, rel))
			contractcheck.FailErr(t, "read preserved input", err)
			if string(got) != want {
				t.Fatalf("changed %s", rel)
			}
		}
	}
}
