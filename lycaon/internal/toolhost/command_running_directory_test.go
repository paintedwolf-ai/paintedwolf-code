//go:build unix

package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestRunningProgramDirectoryMatrix(t *testing.T) {
	helper, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)

	binDir := realTempDir(t)
	pwtool := filepath.Join(binDir, "pwtool")
	catBin := filepath.Join(binDir, "cat")
	for _, bin := range []string{pwtool, catBin} {
		testutil.FailErr(t, "write executable", os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	}

	type callerKind struct {
		name     string
		worker   bool
		readOnly bool
	}
	callers := []callerKind{
		{name: "chat", worker: false, readOnly: false},
		{name: "worker", worker: true, readOnly: false},
		{name: "reviewer", worker: true, readOnly: true},
	}
	layouts := []struct {
		name    string
		several bool
	}{
		{name: "one-folder", several: false},
		{name: "several-folders", several: true},
	}
	cdStates := []struct {
		name   string
		prefix string
		sub    bool
	}{
		{name: "initial-cwd", prefix: "", sub: false},
		{name: "after-cd", prefix: "cd sub && ", sub: true},
	}

	noteMtime := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)

	for _, caller := range callers {
		for _, layout := range layouts {
			t.Run(caller.name+"/"+layout.name, func(t *testing.T) {
				apiDir := realTempDir(t)
				webDir := realTempDir(t)
				scratchDir := realTempDir(t)
				testutil.FailErr(t, "prepare program temp", os.Mkdir(enginepaths.ProgramTempUnder(scratchDir), 0o700))

				api := projectroot.RootRef{ID: "api-id", Label: "api", Variable: "api", Path: apiDir, IsPrimary: true}
				web := projectroot.RootRef{ID: "web-id", Label: "web", Variable: "web", Path: webDir}
				roots := []projectroot.RootRef{api}
				if layout.several {
					roots = append(roots, web)
				}

				seedFiles := func(base string) {
					for _, rel := range []string{"note.txt", filepath.Join("sub", "note.txt")} {
						p := filepath.Join(base, rel)
						testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(p), 0o755))
						testutil.FailErr(t, "write note", os.WriteFile(p, []byte("hello\n"), 0o600))
						testutil.FailErr(t, "chtimes", os.Chtimes(p, noteMtime, noteMtime))
					}
				}
				seedFiles(apiDir)
				if layout.several {
					seedFiles(webDir)
				}

				var branchDir string
				var expectedInitialDir string
				if caller.worker {
					branchDir = realTempDir(t)
					if layout.several {
						apiBranch, err := projectroot.BranchDirForID(api.ID)
						testutil.FailErr(t, "api branch dir", err)
						webBranch, err := projectroot.BranchDirForID(web.ID)
						testutil.FailErr(t, "web branch dir", err)
						seedFiles(filepath.Join(branchDir, apiBranch))
						seedFiles(filepath.Join(branchDir, webBranch))
						expectedInitialDir = filepath.Join(branchDir, apiBranch)
					} else {
						seedFiles(branchDir)
						expectedInitialDir = branchDir
					}
				} else {
					expectedInitialDir = apiDir
				}

				history := &projectroot.History{}
				var lastTC tools.ToolContext
				fixture := programtest.New(t, programtest.Options{
					Owners: productionOwners(),
					Context: func(_ string, tc *tools.ToolContext) {
						tc.Source.Roots = append([]projectroot.RootRef(nil), roots...)
						tc.Source.ActiveRootID = api.ID
						tc.Source.RootHistory = history.View(tc.Identity.ProjectID)
						tc.Source.ReadOnly = caller.readOnly
						if caller.worker {
							tc.Identity.WorkerJobID = "job-" + caller.name
							tc.Source.WorkerBranchRoot = branchDir
							tc.Source.BranchWorkspace = testutil.CompleteBranchWorkspace{}
						}
						tc.Host.SessionScratchDir = scratchDir
						tc.Host.HostResourcePathExtra = []string{binDir}
						lastTC = *tc
					},
				})

				runOK := func(t *testing.T, args map[string]any) string {
					t.Helper()
					out, err := fixture.CallArgs(t, t.Context(), args)
					if err != nil {
						t.Fatalf("command %v failed: %v", args, err)
					}
					outcome := decodeProgramOutcome(t, out)
					if outcome.Status != 0 || outcome.Refusal != nil {
						t.Fatalf("command %v status=%d refusal=%+v stdout=%q stderr=%q", args, outcome.Status, outcome.Refusal, outcome.Stdout, outcome.Stderr)
					}
					return outcome.Stdout
				}

				for _, state := range cdStates {
					t.Run(state.name, func(t *testing.T) {
						wantDir := expectedInitialDir
						if state.sub {
							wantDir = filepath.Join(expectedInitialDir, "sub")
						}

						cases := []struct {
							name       string
							cmd        string
							wantSubstr string
						}{
							{"which", state.prefix + "which pwtool", pwtool},
							{"command-v", state.prefix + "command -v pwtool", pwtool},
							{"command-V", state.prefix + "command -V pwtool", "pwtool is " + pwtool},
							{"type", state.prefix + "type pwtool", "pwtool is " + pwtool},
							{"type-t", state.prefix + "type -t pwtool", "file"},
							{"type-a", state.prefix + "type -a cat", "cat is a native built-in"},
							{"date-r", state.prefix + "date -u -r note.txt +%Y", "2025"},
							{"cd-PWD", state.prefix + `cd "$PWD" && pwd`, wantDir},
							{"cat", state.prefix + "cat note.txt", "hello"},
							{"sed", state.prefix + "sed -n '1p' note.txt", "hello"},
							{"awk", state.prefix + "awk '{print $0}' note.txt", "hello"},
							{"wc", state.prefix + "wc -l note.txt", "1"},
							{"sort", state.prefix + "sort note.txt", "hello"},
							{"grep", state.prefix + "grep -n hello note.txt", "1:hello"},
							{"subshell-which-date", state.prefix + "(which pwtool && date -u -r note.txt +%Y)", pwtool},
						}
						for _, tc := range cases {
							t.Run(tc.name, func(t *testing.T) {
								out := runOK(t, map[string]any{"command": tc.cmd})
								if !strings.Contains(out, tc.wantSubstr) {
									t.Fatalf("%s: stdout=%q, want substring %q", tc.cmd, out, tc.wantSubstr)
								}
							})
						}

						// External program launched with explicit cwd set to the running program's $PWD.
						t.Run("external-with-cwd", func(t *testing.T) {
							extCmd := "PW_ARGV_ECHO=1 external -- " + strconv.Quote(helper) + " '-test.run=^TestArgvEchoHelper$' -- ok"
							out := runOK(t, map[string]any{"command": extCmd, "cwd": wantDir})
							if !strings.Contains(out, "cwd="+wantDir) {
								t.Fatalf("external with cwd=%q: stdout=%q, want cwd=%s", wantDir, out, wantDir)
							}
						})

						// CommandCwd (used by terminal_open / command_exec) accepts the running program's $PWD.
						t.Run("CommandCwd-with-PWD", func(t *testing.T) {
							abs, _, err := projectpaths.CommandCwd(context.Background(), lastTC, wantDir)
							if err != nil {
								t.Fatalf("CommandCwd(%q) failed: %v", wantDir, err)
							}
							if filepath.Clean(abs) != filepath.Clean(wantDir) {
								t.Fatalf("CommandCwd(%q) = %q, want %q", wantDir, abs, wantDir)
							}
						})
					})
				}

				if layout.several {
					t.Run("after-cd-second-folder", func(t *testing.T) {
						wantWebSub := filepath.Join(webDir, "sub")
						if caller.worker {
							webBranch, err := projectroot.BranchDirForID(web.ID)
							testutil.FailErr(t, "web branch dir", err)
							wantWebSub = filepath.Join(branchDir, webBranch, "sub")
						}
						for _, tc := range []struct {
							name, cmd, want string
						}{
							{"which", `cd "$web/sub" && which pwtool`, pwtool},
							{"command-v", `cd "$web/sub" && command -v pwtool`, pwtool},
							{"type", `cd "$web/sub" && type pwtool`, "pwtool is " + pwtool},
							{"date-r", `cd "$web/sub" && date -u -r note.txt +%Y`, "2025"},
							{"cd-PWD", `cd "$web/sub" && cd "$PWD" && pwd`, wantWebSub},
							{"sed", `cd "$web/sub" && sed -n '1p' note.txt`, "hello"},
						} {
							t.Run(tc.name, func(t *testing.T) {
								out := runOK(t, map[string]any{"command": tc.cmd})
								if !strings.Contains(out, tc.want) {
									t.Fatalf("%s: stdout=%q, want substring %q", tc.cmd, out, tc.want)
								}
							})
						}
						abs, _, err := projectpaths.CommandCwd(context.Background(), lastTC, wantWebSub)
						if err != nil {
							t.Fatalf("CommandCwd(%q) failed: %v", wantWebSub, err)
						}
						if filepath.Clean(abs) != filepath.Clean(wantWebSub) {
							t.Fatalf("CommandCwd(%q) = %q, want %q", wantWebSub, abs, wantWebSub)
						}
					})
				}
			})
		}
	}
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve temp dir", err)
	return dir
}

func productionOwners() func(programtest.OwnerPorts) func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
	return func(ports programtest.OwnerPorts) func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		factory, initErr := (programOwnerTools{boundary: ports.Boundary, operations: mutation.Operations{
			Write: &native.WriteTool{Boundary: ports.Boundary}, Delete: &native.DeleteTool{Boundary: ports.Boundary}, Move: &native.MoveTool{Boundary: ports.Boundary}, Copy: &native.CopyTool{Boundary: ports.Boundary}, Mkdir: &native.MkdirTool{Boundary: ports.Boundary}, Chmod: &native.ChmodTool{Boundary: ports.Boundary}, Chown: &native.ChownTool{Boundary: ports.Boundary}, Times: &native.TimesTool{Boundary: ports.Boundary}, Extract: &native.ExtractArchiveTool{Boundary: ports.Boundary},
		}}).compose(ports.Recorder)
		return func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
			if initErr != nil {
				return command.ProgramOwners{}, initErr
			}
			return factory(tc, paths, memory, admission)
		}
	}
}
