package invariants_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestRepositoryReaderRules(t *testing.T) {
	t.Parallel()
	clean := map[string]string{
		"lycaon/internal/git/stub.go":        "package git\n",
		"lycaon/internal/gitexec/stub.go":    "package gitexec\n",
		"lycaon/internal/indexwatch/stub.go": "package indexwatch\n",
		"lycaon/internal/repochange/stub.go": "package repochange\n",
		"lycaon/internal/gitrepo/repository_file.go": "package gitrepo\n\nimport \"os\"\n\ntype File string\n\n" +
			"func OpenFileIn(root *os.Root, name string) (*os.File, error) { return root.Open(name) }\n",
		"lycaon/internal/tools/native/gitcmd/grep.go": "package gitcmd\n\nfunc grep() {}\n\nvar _ = grep\n",
		"lycaon/internal/layeredfs/recovery/stub.go":  "package recovery\n",
		"lycaon/internal/workspace/stub.go":           "package workspace\n",
		"lycaon/internal/layeredfs/privategit/private_repo.go": "package privategit\n\nimport \"os\"\n\n" +
			"func openPrivateRepo(dir string) (*os.Root, error) { return openFolderBelow(dir) }\n\n" +
			"func openFolderBelow(dir string) (*os.Root, error) { return os.OpenRoot(dir) }\n\n" +
			"func openFolderIn(root *os.Root) (*os.File, error) { return root.Open(\".\") }\n\n" +
			"func write(name string) (*os.File, error) { return os.OpenFile(name, os.O_CREATE|os.O_WRONLY, 0o600) }\n\n" +
			"var _, _, _ = openPrivateRepo, openFolderIn, write\n",
	}
	resolver := invariantstest.Rule(t, forbiddencalls.Family, "a-repository-is-found-by-the-resolver")
	resolver.Exempt = nil // None of its places are in the fixture.
	for _, tc := range []struct {
		args string
		want invariantstest.Outcome
	}{
		{`dir, ".git"`, invariantstest.Passes},
		{`dir, ".git", "config"`, invariantstest.Violates},
	} {
		const file = "internal/layeredfs/privategit/layout.go"
		corpus := invariantstest.Fixture(t, invariantstest.With(clean, map[string]string{
			"lycaon/internal/layeredfs/stub.go":            "package layeredfs\n",
			"lycaon/internal/layeredfs/adapter/stub.go":    "package adapter\n",
			"lycaon/internal/layeredfs/checkpoint/stub.go": "package checkpoint\n",
			"lycaon/internal/layeredfs/claim/stub.go":      "package claim\n",
			"lycaon/" + file: `package privategit
import "path/filepath"
func resolveSourceRepoLayout() {}
func config(dir string) string { return filepath.Join(` + tc.args + `) }
`,
		}))
		result := invariants.Evaluate(corpus, resolver)
		invariantstest.Expect(t, result, tc.want, 0)
		if tc.want == invariantstest.Violates {
			invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, 4, 50, invariants.ID{Call: "check", Finding: "violation", Key: file + ":config"})
		}
	}
	files := invariantstest.Rule(t, forbiddencalls.Family, "repository-files-are-read-by-one-reader")
	folders := invariantstest.Rule(t, forbiddencalls.Family, "worker-repositories-are-opened-by-one-reader")
	// The fixture holds one of the places each rule exempts.
	files.Exempt = slices.DeleteFunc(slices.Clone(files.Exempt), func(e invariants.Exemption) bool {
		return e.Key != "internal/gitrepo/repository_file.go:OpenFileIn"
	})
	folders.Exempt = slices.DeleteFunc(slices.Clone(folders.Exempt), func(e invariants.Exemption) bool {
		return e.Key != "internal/layeredfs/privategit/private_repo.go:openFolderBelow"
	})
	reader := func(body string) map[string]string {
		return invariantstest.With(clean, map[string]string{
			"lycaon/internal/layeredfs/privategit/bypass.go": "package privategit\n\nimport \"os\"\n\n" + body + "\n",
		})
	}
	for _, tc := range []struct {
		name  string
		rule  invariants.Invariant
		files map[string]string
		want  invariantstest.Outcome
		owner string
	}{
		{"files clean", files, clean, invariantstest.Passes, ""},
		{"folders clean", folders, clean, invariantstest.Passes, ""},
		{"path read", files, reader("func head(dir string) { _, _ = os.ReadFile(dir + \"/HEAD\") }"), invariantstest.Violates, "head"},
		{"read below an opened folder", files, reader("func head(root *os.Root) { _, _ = root.ReadFile(\"HEAD\") }"), invariantstest.Violates, "head"},
		{"opener kept as a value", files, reader("var open = os.Open"), invariantstest.Violates, "<package>"},
		{"opened to read and write", files, reader("func head(n string) { _, _ = os.OpenFile(n, os.O_RDWR, 0) }"), invariantstest.Violates, "head"},
		{"flags not known", files, reader("func head(n string, flags int) { _, _ = os.OpenFile(n, flags, 0) }"), invariantstest.Violates, "head"},
		{"folder opened by its path", folders, reader("func again(dir string) { _, _ = os.OpenRoot(dir) }"), invariantstest.Violates, "again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, tc.files), tc.rule)
			invariantstest.Expect(t, result, tc.want, 0)
			if tc.owner != "" {
				const file = "internal/layeredfs/privategit/bypass.go"
				invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, 5, result.Violations[0].Column, invariants.ID{Call: "check", Finding: "violation", Key: file + ":" + tc.owner})
			}
		})
	}
}

func TestAHeldViewStartsNoProcess(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "a-held-view-starts-no-process")
	for step, at := range map[string]struct {
		file, owner string
		line        int
	}{
		"Files":  {},
		"Index":  {"internal/layeredfs/privategit/read.go", "list", 14},
		"Shared": {"internal/gitrepo/read.go", "Read", 5},
	} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/gitexec/git.go": "package gitexec\n\nfunc Run() {}\n",
				"lycaon/internal/layeredfs/privategit/read.go": `package privategit

import (
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

func Files() {}

func Shared() { gitrepo.Read() }

func Index() { list() }

func list() { gitexec.Run() }
`,
				"lycaon/internal/gitrepo/read.go": "package gitrepo\n\nimport \"os\"\n\nfunc Read() { _, _ = os.StartProcess(\"git\", nil, nil) }\n",
				"lycaon/internal/layeredfs/core.go": `package layeredfs

type Core struct{}

func (c *Core) BeginCheckpointBarrier() {}

func (c *Core) CheckpointBarrierValid() {}

func (c *Core) EndCheckpointBarrier() {}

func (c *Core) SyncGitOverlayTo() {}
`,
				"lycaon/internal/layeredfs/checkpoint/publisher.go": `package checkpoint

type GitReader interface{ Hold() }

type Publisher struct{}

func (p *Publisher) heldChanges() {}

func (p *Publisher) captureView() {}

var _ = []func(*Publisher){(*Publisher).heldChanges, (*Publisher).captureView}
`,
				"lycaon/internal/workspace/hold.go": `package workspace

import "github.com/lycaon/lycaon/internal/layeredfs/privategit"

type gitHold struct{}

func (h *gitHold) BeforeHold() { privategit.Index() }

func (h *gitHold) Hold() { privategit.` + step + `() }

var _, _ = (*gitHold).BeforeHold, (*gitHold).Hold
`,
			}), rule)
			if at.file == "" {
				invariantstest.Expect(t, result, invariantstest.Passes, 0)
				return
			}
			invariantstest.Expect(t, result, invariantstest.Violates, 0)
			invariantstest.ExpectSite(t, result.Violations, "lycaon/"+at.file, at.line, result.Violations[0].Column, invariants.ID{Call: "check", Finding: "violation", Key: at.file + ":" + at.owner})
		})
	}
}
