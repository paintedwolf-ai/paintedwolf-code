package contract

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"gopkg.in/yaml.v3"
)

func TestSelectedReleaseControllerAdmission(t *testing.T) {
	root, repo := contractcheck.RepoRoot(t), t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = repo
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	run("git", "init", "-b", "main")
	run("git", "config", "user.name", "Release test")
	run("git", "config", "user.email", "release@example.com")
	write := func(path, text string, mode os.FileMode) {
		t.Helper()
		contractcheck.FailErr(t, "write "+path, os.WriteFile(filepath.Join(repo, path), []byte(text), mode))
	}
	write("VERSION", "1.0.0\n", 0o644)
	write("RELEASE_BUILD", "1\n", 0o644)
	run("git", "add", "VERSION", "RELEASE_BUILD")
	run("git", "commit", "-m", "Release snapshot")
	selected := run("git", "rev-parse", "HEAD")
	selectedTree := run("git", "rev-parse", selected+"^{tree}")
	run("git", "tag", "v1.0.0")
	run("git", "tag", "v9.9.9")
	write("VERSION", "1.0.1\n", 0o644)
	write("RELEASE_BUILD", "2\n", 0o644)
	run("git", "add", "VERSION", "RELEASE_BUILD")
	run("git", "commit", "-m", "Later work")
	later := run("git", "rev-parse", "HEAD")
	laterTree := run("git", "rev-parse", later+"^{tree}")
	run("git", "checkout", "-b", "unlanded")
	write("VERSION", "1.0.2\n", 0o644)
	write("RELEASE_BUILD", "3\n", 0o644)
	run("git", "add", "VERSION", "RELEASE_BUILD")
	run("git", "commit", "-m", "Unlanded work")
	run("git", "tag", "v1.0.2")
	run("git", "checkout", "main")
	run("git", "remote", "add", "origin", repo)
	contractcheck.FailErr(t, "create fixture scripts", os.MkdirAll(filepath.Join(repo, "scripts", "ci_policy"), 0o755))
	for _, name := range []string{
		"release-source-validate.sh",
		"semver-compare.py",
		"release_semver.py",
		"verification_plan.py",
		"ci_policy/__init__.py",
		"ci_policy/github.py",
		"ci_policy/qualification_source.py",
	} {
		data, err := os.ReadFile(filepath.Join(root, "scripts", name))
		contractcheck.FailErr(t, "read "+name, err)
		write("scripts/"+name, string(data), 0o644)
	}
	python, err := exec.LookPath("python3")
	contractcheck.FailErr(t, "find Python", err)
	contractcheck.FailErr(t, "create test executables", os.Mkdir(filepath.Join(repo, "bin"), 0o755))
	// Qualification API evidence is mocked; provenance and workflow shell run unchanged.
	write("bin/python3", "#!/bin/sh\nif [ \"$1\" = scripts/ci_verification.py ]; then\n printf '%s' \"$3\" > \"$QUALIFICATION_RECORD\"\n exit \"$QUALIFICATION_STATUS\"\nfi\nexec \""+python+"\" \"$@\"\n", 0o755)
	var release struct {
		Jobs map[string]struct{ Steps []struct{ Run string } }
	}
	contractcheck.FailErr(t, "decode release workflow",
		yaml.Unmarshal([]byte(contractcheck.ReadRepoFile(t, root, ".github/workflows/release.yml")), &release))
	admission := ""
	for _, step := range release.Jobs["classify"].Steps {
		if strings.Contains(step.Run, "source_sha=") {
			admission = step.Run
			break
		}
	}
	if admission == "" {
		t.Fatal("missing source admission")
	}
	wantController := func(source, tree, publish string) string {
		return "controller_sha=" + later + "\nsource_sha=" + source + "\nsource_tree=" + tree + "\npublish=" + publish + "\n"
	}
	cases := []struct{ name, tag, ref, event, sha, qualification, diagnostic, want string }{
		{"qualified snapshot", "v1.0.0", "refs/heads/main", "workflow_dispatch", later, "0", "", wantController(selected, selectedTree, "true")},
		{"dry run", "", "refs/heads/main", "workflow_dispatch", later, "1", "", wantController(later, laterTree, "false")},
		{"wrong controller", "v1.0.0", "refs/heads/feature", "workflow_dispatch", later, "0", "main release controller", ""},
		{"unqualified", "v1.0.0", "refs/heads/main", "workflow_dispatch", later, "1", "", ""},
		{"unlanded", "v1.0.2", "refs/heads/main", "workflow_dispatch", later, "0", "has not landed", ""},
		{"wrong version", "v9.9.9", "refs/heads/main", "workflow_dispatch", later, "0", "does not match VERSION", ""},
		{"missing tag", "v8.0.0", "refs/heads/main", "workflow_dispatch", later, "0", "couldn't find remote ref", ""},
		{"tag push", "", "refs/tags/v1.0.0", "push", selected, "0", "", wantController(selected, selectedTree, "true")},
		{"changed tag", "", "refs/tags/v1.0.0", "push", later, "0", "tag changed", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outputFile, record := filepath.Join(t.TempDir(), "output"), filepath.Join(t.TempDir(), "qualification")
			cmd := exec.Command("bash", "-c", admission)
			cmd.Dir = repo
			refType := "branch"
			if tc.event == "push" {
				refType = "tag"
			}
			cmd.Env = append(os.Environ(), "PATH="+filepath.Join(repo, "bin")+":"+os.Getenv("PATH"), "REQUESTED_TAG="+tc.tag, "GITHUB_EVENT_NAME="+tc.event, "GITHUB_REF="+tc.ref, "GITHUB_REF_TYPE="+refType, "GITHUB_REF_NAME=v1.0.0", "GITHUB_SHA="+tc.sha, "GITHUB_OUTPUT="+outputFile, "QUALIFICATION_RECORD="+record, "QUALIFICATION_STATUS="+tc.qualification)
			output, err := cmd.CombinedOutput()
			if (err == nil) != (tc.want != "") || !strings.Contains(string(output), tc.diagnostic) {
				t.Fatalf("admission: %v\n%s", err, output)
			}
			admitted, _ := os.ReadFile(outputFile)
			if string(admitted) != tc.want {
				t.Fatalf("admitted %q, want %q", admitted, tc.want)
			}
			checked, _ := os.ReadFile(record)
			if tc.name == "qualified snapshot" && string(checked) != selected {
				t.Fatalf("qualification checked %q instead of %s", checked, selected)
			}
		})
	}
}
