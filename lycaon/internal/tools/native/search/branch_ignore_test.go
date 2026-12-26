package search

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSearchUsesTheAddressedRootsExcludes(t *testing.T) {
	for _, mode := range []string{"project", "worker", "worker-second"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, nil)
			address := h.root
			if mode != "worker" {
				path, err := filepath.EvalSymlinks(t.TempDir())
				testutil.FailErr(t, "resolve second root", err)
				address = path
				h.tc.Source.Roots = append(h.tc.Source.Roots, projectroot.RootRef{ID: "r2", Label: "second", Path: address})
				h.tc.Source.ActiveRootID = "r2"
			}
			if mode != "project" {
				branch, err := filepath.EvalSymlinks(t.TempDir())
				testutil.FailErr(t, "resolve branch", err)
				h.tc.Source.WorkerBranchRoot = branch
				h.tc.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
				address = branch
				if mode == "worker-second" {
					for _, root := range h.tc.Source.Roots {
						dir, err := projectroot.BranchDirForID(root.ID)
						testutil.FailErr(t, "branch directory", err)
						testutil.FailErr(t, "create branch folder", os.Mkdir(filepath.Join(branch, dir), 0o755))
						if root.ID == h.tc.Source.ActiveRootID {
							address = filepath.Join(branch, dir)
						}
					}
				}
			}
			initGitCheckout(t, address, map[string]string{"visible.txt": "keep\n"})
			seed(t, address, map[string]string{
				".git/info/exclude": "local.txt\n",
				".gitignore":        "shared.txt\n",
				".ignore":           "plain.txt\n",
				"local.txt":         "local\n",
				"shared.txt":        "shared\n",
				"plain.txt":         "plain\n",
			})
			h.cwd = address
			for _, argv := range [][]string{
				{"rg", "--files"},
				{"tree", "-J", "--noreport", "--gitignore"},
				{"rg", "--no-ignore", "--files"},
				{"tree", "-J", "--noreport"},
			} {
				run := h.exec("", argv...)
				t.Logf("%v status=%d stdout=%q stderr=%q err=%v", argv, run.result.Status, run.stdout, run.stderr, run.err)
				if run.err != nil || run.result.Status != 0 {
					t.Errorf("%v failed", argv)
					continue
				}
				var names []string
				if argv[0] == "tree" {
					var nodes []struct {
						Contents []struct{ Name string }
					}
					testutil.FailErr(t, "decode tree", json.Unmarshal([]byte(run.stdout), &nodes))
					for _, node := range nodes {
						for _, child := range node.Contents {
							names = append(names, child.Name)
						}
					}
				} else {
					names = strings.Fields(run.stdout)
				}
				want := []string{"visible.txt"}
				if slices.Contains(argv, "--no-ignore") || argv[0] == "tree" && !slices.Contains(argv, "--gitignore") {
					want = []string{"local.txt", "plain.txt", "shared.txt", "visible.txt"}
				}
				slices.Sort(names)
				if !slices.Equal(names, want) {
					t.Errorf("%v found %q, want %q", argv, names, want)
				}
			}
		})
	}
}

func TestSearchReportsAnUnreadableExclude(t *testing.T) {
	for _, mode := range []string{"project", "worker"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, nil)
			address := h.root
			if mode == "worker" {
				branch, err := filepath.EvalSymlinks(t.TempDir())
				testutil.FailErr(t, "resolve branch", err)
				h.tc.Source.WorkerBranchRoot = branch
				h.tc.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
				address = branch
			}
			initGitCheckout(t, address, map[string]string{"visible.txt": "keep\n"})
			seed(t, address, map[string]string{".git/info/exclude": "local.txt\n", "local.txt": "excluded\n"})
			h.cwd = address
			path := filepath.Join(address, ".git", "info", "exclude")
			for _, argv := range [][]string{{"rg", "--files"}, {"tree", "-J", "--noreport", "--gitignore"}} {
				before := h.exec("", argv...)
				if before.err != nil || before.result.Status != 0 || strings.Contains(before.stdout, "local.txt") || !strings.Contains(before.stdout, "visible.txt") {
					t.Fatalf("bad control %v: %+v", argv, before)
				}
				testutil.FailErr(t, "restrict exclude file", os.Chmod(path, 0))
				if _, err := os.ReadFile(path); !os.IsPermission(err) {
					t.Fatalf("wanted permission denied for exclude, got %v", err)
				}
				result := h.exec("", argv...)
				testutil.FailErr(t, "restore exclude file", os.Chmod(path, 0o600))
				if result.err == nil && result.result.Status == 0 && result.stderr == "" {
					t.Errorf("%v before %q, unreadable %q, no error", argv, before.stdout, result.stdout)
				}
			}
		})
	}
}
