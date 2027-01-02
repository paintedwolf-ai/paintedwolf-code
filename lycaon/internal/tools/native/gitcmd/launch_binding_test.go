package gitcmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// boundLaunch is what one admitted launch carried.
type boundLaunch struct {
	workspace      string
	workspaceEmpty bool
	services       int
	writes         []string
}

var errLaunchObserved = errors.New("launch observed")

func argvFields(words []string) commandprogram.Fields {
	fields := make(commandprogram.Fields, len(words))
	for i, word := range words {
		fields[i] = commandprogram.Field{Value: word}
	}
	return fields
}

// Every form's launch follows the effects its selected mode declares. A form
// that writes gets a private, empty directory that is gone afterwards; a form
// that needs egress gets a credential service; a form whose operand it writes
// may write that operand; and no other form gets any of them.
func TestEveryGitFormBindsTheLaunchItsSelectedEffectDeclares(t *testing.T) {
	invocations := [][]string{
		{"git", "mv", "-n", "sub/b.txt", "sub/c.txt"},
		{"git", "rm", "-n", "sub/b.txt"},
		{"git", "clean", "-f"},
		{"git", "stash", "show"},
		{"git", "apply", "new.txt"},
		{"git", "worktree", "add", "linked", "topic"},
		{"git", "worktree", "remove", "linked"},
		{"git", "fetch", "origin"},
		{"git", "pull", "origin", "main"},
		{"git", "push", "origin", "main"},
		{"git", "ls-remote", "origin"},
		{"git", "init", "fresh-repo"},
		{"git", "clone", "REMOTE", "cloned"},
	}
	for _, name := range sortedForms(formInvocations) {
		if form := formInvocations[name]; !form.unlaunched {
			invocations = append(invocations, form.argv)
		}
	}
	for _, argv := range invocations {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			h := newApplyHarness(t)
			origin := h.bareRemote(t, "origin.git")
			h.git("remote", "add", "origin", origin)
			h.approveWrite(origin)
			argv := slices.Clone(argv)
			for i, word := range argv {
				if word == "REMOTE" {
					argv[i] = origin
				}
			}
			var launches []boundLaunch
			h.owners.Launch = func(_ context.Context, tc tools.ToolContext, _, _ string, services []confine.HostService) (lycexec.LaunchPlan, func(context.Context, tools.AgentLaunchOutcome), error) {
				launch := boundLaunch{workspace: tc.Host.ActionWorkspace.Path(), services: len(services), writes: tc.Files.GrantedWriteRoots}
				if launch.workspace != "" {
					entries, err := os.ReadDir(launch.workspace)
					launch.workspaceEmpty = err == nil && len(entries) == 0
				}
				launches = append(launches, launch)
				return lycexec.LaunchPlan{}, nil, errLaunchObserved
			}
			if got := h.exec(argv...); !errors.Is(got.err, errLaunchObserved) {
				t.Fatalf("never reached its launch: status=%d err=%v stderr=%s", got.result.Status, got.err, got.stderr)
			}
			if len(launches) != 1 {
				t.Fatalf("bound %d launches, want 1", len(launches))
			}
			launch := launches[0]

			name, ok := h.owners.Resolve(argvFields(argv))
			spec := h.owners.specs[name]
			if !ok || spec.Name == "" {
				t.Fatalf("%v names no served form", argv)
			}
			bound, err := commandmode.BindSearchArgv(spec, argvFields(argv))
			testutil.FailErr(t, "bind argv", err)
			mode, _ := commandmode.SelectMode(spec, bound)
			effect, declared := spec.Effect(mode)
			if !declared {
				t.Fatalf("%s selects undeclared mode %q", name, mode)
			}
			operation, _ := spec.SelectOperationMode(commandmode.Facts(bound))

			writes := effect.Mutates() && !operation.ReadOnly
			if (launch.workspace != "") != writes || launch.workspaceEmpty != writes {
				t.Errorf("workspace %q (empty %t), want one = %t", launch.workspace, launch.workspaceEmpty, writes)
			}
			if launch.workspace != "" {
				if _, err := os.Lstat(launch.workspace); !os.IsNotExist(err) {
					t.Errorf("workspace outlived its command: %v", err)
				}
				if slices.Contains(launch.writes, launch.workspace) {
					t.Error("workspace was also granted as an ordinary write root")
				}
			}
			if (launch.services > 0) != effect.Egress() {
				t.Errorf("%d host services, want any = %t", launch.services, effect.Egress())
			}
			if operand := operation.WritesOperand; operand != nil {
				target := filepath.Join(h.root, bound.Operands()[*operand].Value)
				if !slices.Contains(launch.writes, target) && !slices.Contains(launch.writes, filepath.Dir(target)) {
					t.Errorf("launch may write %v, want the place that holds %s", launch.writes, target)
				}
			}
			// Independent target expectations for init and clone so a dropped
			// write target, parent-project fallback, or extra write grant to a
			// local clone source fails.
			switch {
			case len(argv) >= 3 && argv[1] == "init" && argv[2] == "sub":
				wantTarget := filepath.Join(h.root, argv[2])
				if !slices.Contains(launch.writes, wantTarget) {
					t.Errorf("git init %q launch writes = %v, want exact target %s", argv[2], launch.writes, wantTarget)
				}
				if slices.Contains(launch.writes, h.root) {
					t.Errorf("git init %q granted write access to parent project root %s: %v", argv[2], h.root, launch.writes)
				}
			case len(argv) >= 4 && argv[1] == "clone" && argv[3] == "sub/cloned":
				wantDestDir := filepath.Dir(filepath.Join(h.root, argv[3]))
				if !slices.Contains(launch.writes, wantDestDir) {
					t.Errorf("git clone launch writes = %v, want destination parent %s", launch.writes, wantDestDir)
				}
				if slices.Contains(launch.writes, h.root) {
					t.Errorf("git clone granted write access to parent project root %s: %v", h.root, launch.writes)
				}
				if slices.Contains(launch.writes, origin) {
					t.Errorf("git clone granted write access to local source %s: %v", origin, launch.writes)
				}
			}
		})
	}
}

// A preview changes nothing, so it runs where nothing may be written.
func TestGitPreviewsRunWithoutWriteAccess(t *testing.T) {
	for _, argv := range [][]string{
		{"git", "mv", "-n", "sub/b.txt", "sub/c.txt"},
		{"git", "rm", "-n", "sub/b.txt"},
		{"git", "clean", "-n"},
	} {
		t.Run(argv[1], func(t *testing.T) {
			h := newApplyHarness(t)
			h.tc.Source.ReadOnly = true
			paths, err := projectpaths.NewProgramPaths(t.Context(), h.owners.Boundary, h.tc, "")
			testutil.FailErr(t, "bind read-only paths", err)
			h.paths = paths
			before := h.git("status", "--porcelain")
			got := h.exec(argv...)
			if got.err != nil || got.result.Status != 0 || got.stdout == "" {
				t.Fatalf("status=%d err=%v stdout=%q stderr=%s", got.result.Status, got.err, got.stdout, got.stderr)
			}
			if after := h.git("status", "--porcelain"); after != before {
				t.Fatalf("preview changed the tree:\n%s\nwant\n%s", after, before)
			}
		})
	}
}
