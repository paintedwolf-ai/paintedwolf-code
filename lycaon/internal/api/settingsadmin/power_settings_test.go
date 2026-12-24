package settingsadmin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// A running change is named by its project wherever the checkout lies.
func TestAGitChangeIsNamedByItsProject(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve folder", err)
	repo, worktree := filepath.Join(root, "repo"), filepath.Join(root, "elsewhere", "chat")
	nested := filepath.Join(repo, "app")
	testutil.FailErr(t, "create repository", os.MkdirAll(nested, 0o755))
	gittest.Run(t, repo, "init")
	gittest.Run(t, repo, "-c", "user.name=Ann", "-c", "user.email=ann@example.test", "commit", "--allow-empty", "-m", "Base")
	gittest.Run(t, repo, "worktree", "add", worktree)
	whole := []project.Project{{Name: "Whole", Roots: []project.Root{{Path: repo}}}}
	part := []project.Project{
		{Name: "Other", Roots: []project.Root{{Path: filepath.Join(root, "other")}}},
		{Name: "Part", Roots: []project.Root{{Path: nested}}},
	}
	for _, tc := range []struct {
		name, dir, want string
		projects        []project.Project
	}{
		{"its folder", repo, "Whole", whole},
		{"a chat's worktree", worktree, "Whole", whole},
		{"a project inside the repository", repo, "Part", part},
		{"no project", repo, "repo", nil},
	} {
		if got := changedProjectName(tc.projects, tc.dir); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
