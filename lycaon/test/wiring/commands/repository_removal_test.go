package commands

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// repositoryShapes make the folder named by dir. main is a repository beside it.
var repositoryShapes = map[string]struct {
	make func(t *testing.T, main, dir string)
	// history reports that the folder holds Git history of its own.
	history bool
}{
	"repository": {func(t *testing.T, _, dir string) { seedRepository(t, dir) }, true},
	"nested": {func(t *testing.T, _, dir string) {
		seedRepository(t, dir)
		seedRepository(t, filepath.Join(dir, "vendor", "inner"))
	}, true},
	"folder of repositories": {func(t *testing.T, _, dir string) {
		seedRepository(t, filepath.Join(dir, "one"))
		seedRepository(t, filepath.Join(dir, "two"))
	}, true},
	"bare":      {func(t *testing.T, main, dir string) { gittest.Run(t, main, "clone", "-q", "--bare", main, dir) }, true},
	"worktree":  {func(t *testing.T, main, dir string) { gittest.Run(t, main, "worktree", "add", "-q", "--detach", dir) }, false},
	"submodule": {submodule, false},
}

func seedRepository(t *testing.T, dir string) {
	t.Helper()
	testutil.FailErr(t, "create folder", os.MkdirAll(dir, 0o755))
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("Guidance.\n"), 0o644))
	gittest.InitCommit(t, dir, "seed")
}

// submodule is a folder whose .git file points into the repository around it.
func submodule(t *testing.T, main, dir string) {
	t.Helper()
	store := filepath.Join(main, ".git", "modules", "part")
	gittest.Run(t, main, "clone", "-q", "--separate-git-dir", store, main, dir)
}

var removalWays = map[string]func(path, away string) string{
	"rm":     func(path, _ string) string { return `rm -rf '` + path + `'` },
	"find":   func(path, _ string) string { return `find '` + path + `' -delete` },
	"python": func(path, _ string) string { return `python3 -c 'import shutil; shutil.rmtree("` + path + `")'` },
	"mv":     func(path, away string) string { return `mv '` + path + `' '` + away + `'` },
}

type removalChat struct {
	*commandProgramSession
	config        *llm.MockConfig
	project, main string
	scratch       string
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve temporary folder", err)
	return dir
}

func newRemovalChat(t *testing.T, host *programHost) removalChat {
	t.Helper()
	c := removalChat{project: realTempDir(t), main: filepath.Join(realTempDir(t), "main")}
	testutil.FailErr(t, "seed project", os.WriteFile(filepath.Join(c.project, "README.md"), []byte("seed\n"), 0o644))
	gittest.InitCommit(t, c.project, "seed")
	seedRepository(t, c.main)
	c.config = &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done."}}}
	c.commandProgramSession = host.withClientAt(t, c.project, llm.NewMockProvider(c.config), wire.CreateSessionRequest{}, "")
	c.h.SeedProgress(t, t.Context(), c.session)
	c.scratch = c.scratchDir(t)
	return c
}

func (c removalChat) run(t *testing.T, id, program string) (cards int) {
	t.Helper()
	before := approvalCards(t, c.commandProgramSession)
	c.config.Responses[0].ToolCalls = []llm.MockToolCall{{ID: id, Name: "command", Args: map[string]any{"command": program}}}
	promptDeciding(t, c.commandProgramSession, approveCard)
	t.Logf("%s: %+v", program, c.outcome(t, id))
	return approvalCards(t, c.commandProgramSession) - before
}

func present(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// A folder that holds a whole repository goes like any other folder: silently in
// the chat's scratch, and after one question in the project, however it is removed.
func TestAWholeRepositoryIsRemovedAlikeEveryWay(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	host := newProgramHost(t)
	for shape, made := range repositoryShapes {
		for way, program := range removalWays {
			for _, scratch := range []bool{true, false} {
				place := "project"
				if scratch {
					place = "scratch"
				}
				t.Run(shape+"/"+way+"/"+place, func(t *testing.T) {
					c := newRemovalChat(t, host)
					dir, away := filepath.Join(c.project, "clone"), filepath.Join(c.scratch, "away")
					if scratch {
						dir, away = filepath.Join(c.scratch, "clone"), filepath.Join(c.project, "away")
					}
					made.make(t, c.main, dir)
					cards := c.run(t, "remove", program(dir, away))
					if present(dir) {
						t.Fatalf("%s is still there", dir)
					}
					if asks := made.history && !scratch; asks && cards != 1 || scratch && cards != 0 || cards > 1 {
						t.Errorf("%d questions", cards)
					}
					if way == "mv" && made.history && shape != "bare" && shape != "folder of repositories" && gittest.Run(t, away, "rev-parse", "HEAD") == "" {
						t.Error("the moved repository has lost its history")
					}
					if shape == "repository" && way == "rm" && !scratch && !heldForUndo(t, c.project) {
						t.Error("the removed repository is not kept for undo")
					}
				})
			}
		}
	}
}

// A folder that mv replaces is removed too, so its repository is asked about.
func TestAMoveOverARepositoryAsks(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	c := newRemovalChat(t, newProgramHost(t))
	seedRepository(t, filepath.Join(c.project, "clone"))
	testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(c.project, "next"), 0o755))
	cards := c.run(t, "replace", `mv -T '`+filepath.Join(c.project, "next")+`' '`+filepath.Join(c.project, "clone")+`'`)
	if gone := !present(filepath.Join(c.project, "clone", ".git")); gone != (cards == 1) || cards > 1 {
		t.Errorf("repository gone %t after %d questions", gone, cards)
	}
}

// heldForUndo reports a whole .git among the project's recovery copies.
func heldForUndo(t *testing.T, project string) bool {
	t.Helper()
	found := false
	testutil.FailErr(t, "walk recovery", filepath.WalkDir(filepath.Join(project, ".paintedwolf", "recovery"), func(path string, _ fs.DirEntry, err error) error {
		found = found || filepath.Base(path) == "HEAD" && filepath.Base(filepath.Dir(path)) == ".git"
		return err
	}))
	return found
}

// What is less than a whole repository, and a repository that something else
// still works with, stays where it is without a question.
func TestARepositoryInUseOrInPartStays(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	host := newProgramHost(t)
	for way, program := range removalWays {
		for what, pick := range map[string]func(t *testing.T, c removalChat) string{
			"metadata": func(t *testing.T, c removalChat) string {
				seedRepository(t, filepath.Join(c.project, "clone"))
				return filepath.Join(c.project, "clone", ".git")
			},
			"metadata in scratch": func(t *testing.T, c removalChat) string {
				seedRepository(t, filepath.Join(c.scratch, "clone"))
				return filepath.Join(c.scratch, "clone", ".git")
			},
			"one file": func(t *testing.T, c removalChat) string {
				seedRepository(t, filepath.Join(c.project, "clone"))
				return filepath.Join(c.project, "clone", ".git", "config")
			},
			"repository of a worktree": func(t *testing.T, c removalChat) string {
				dir := filepath.Join(c.project, "clone")
				seedRepository(t, dir)
				gittest.Run(t, dir, "worktree", "add", "-q", "--detach", filepath.Join(c.project, "other"))
				return dir
			},
			"attached folder": func(_ *testing.T, c removalChat) string { return c.project },
		} {
			t.Run(way+"/"+what, func(t *testing.T) {
				c := newRemovalChat(t, host)
				path := pick(t, c)
				git := path
				if what == "repository of a worktree" || what == "attached folder" {
					git = filepath.Join(path, ".git")
				}
				away := filepath.Join(c.scratch, "away")
				if what == "metadata in scratch" {
					away = filepath.Join(c.project, "away")
				}
				cards := c.run(t, "remove", program(path, away))
				if git == filepath.Join(path, ".git") {
					git = filepath.Join(git, "HEAD")
				}
				if !present(git) || cards != 0 {
					t.Errorf("present %t, %d questions", present(git), cards)
				}
			})
		}
	}
}
