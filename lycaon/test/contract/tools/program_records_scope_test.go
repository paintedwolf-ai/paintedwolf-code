package contract

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

func TestProgramFilesRespectBothProfiles(t *testing.T) {
	open := sandbox.ToolProfile{ID: "implement", Tools: map[string]bool{"*": true}, CommandEffects: toolcontract.AllCommandEffects()}
	narrow := open
	narrow.CommandScope = recordrelations.CommandScopeRecords
	for _, pair := range []struct {
		name         string
		pinned, live sandbox.ToolProfile
	}{
		{"unrestricted", open, open},
		{"widened", narrow, open},
		{"narrowed", open, narrow},
	} {
		t.Run(pair.name, func(t *testing.T) {
			f := toolfixture.NewProgramFixture(t)
			current := pair.pinned
			f.Host.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
				return []sandbox.ToolProfile{current}
			})
			ctx, err := f.Host.Boundary.WithToolProfileSnapshot(sandbox.WithSessionID(t.Context(), f.Seed.Session), open.ID)
			contractcheck.FailErr(t, "pin command profile", err)
			current = pair.live
			root := f.Seed.Dir
			contractcheck.FailErr(t, "prepare script", os.WriteFile(filepath.Join(root, "unit"), []byte("value=one\n"), 0o600))
			destPath := filepath.Join(root, "destination")
			contractcheck.FailErr(t, "prepare destination", os.WriteFile(destPath, []byte("original\n"), 0o600))
			denied := pair.pinned.CommandScope == narrow.CommandScope || pair.live.CommandScope == narrow.CommandScope
			for _, source := range []string{"source ./unit", "read value < unit", "echo updated > destination", "[[ -f unit ]]", "for name in un*; do value=$name; done", "external -- /usr/bin/printf admitted"} {
				tc := gitProgramContext(root)
				tc.Identity.Agent = open.ID
				reader := "person"
				if pair.pinned.CommandScope == narrow.CommandScope {
					tc.Identity.ParentSessionID = "parent"
					reader = "coordinator"
				}
				raw, err := f.InvokeToolContext(t, ctx, "command", map[string]any{"command": source}, tc)
				contractcheck.FailErr(t, source, err)
				var out command.ProgramOutcome
				contractcheck.FailErr(t, "command result", json.Unmarshal([]byte(raw), &out))
				if denied {
					if out.Refusal == nil || out.Refusal.Code != policycode.CommandRecordsNotAvailable.String() || out.Refusal.Details["records_reader"] != reader {
						t.Errorf("%s: state=%s stop=%s refusal=%+v", source, out.State, out.StopCode, out.Refusal)
					}
					if source == "echo updated > destination" {
						got, readErr := os.ReadFile(destPath)
						contractcheck.FailErr(t, "read destination after denied redirect", readErr)
						if string(got) != "original\n" {
							t.Errorf("denied redirect mutated destination: got %q, want %q", string(got), "original\n")
						}
					}
					if source == "external -- /usr/bin/printf admitted" && out.Stdout != "" {
						t.Errorf("denied external command launched unexpectedly: stdout=%q", out.Stdout)
					}
				} else {
					if out.State != "completed" || out.Status != 0 {
						t.Errorf("unrestricted %s: state=%s stop=%s refusal=%+v", source, out.State, out.StopCode, out.Refusal)
					}
					if source == "echo updated > destination" {
						got, readErr := os.ReadFile(destPath)
						contractcheck.FailErr(t, "read destination after allowed redirect", readErr)
						if string(got) != "updated\n" {
							t.Errorf("allowed redirect did not update destination: got %q, want %q", string(got), "updated\n")
						}
					}
					if source == "external -- /usr/bin/printf admitted" && out.Stdout != "admitted" {
						t.Errorf("allowed external command stdout = %q, want %q", out.Stdout, "admitted")
					}
				}
			}
		})
	}
}

func TestProgramFilesFollowChildDirectory(t *testing.T) {
	f := toolfixture.NewProgramFixture(t)
	root := f.Seed.Dir
	contractcheck.FailErr(t, "create subfolder", os.Mkdir(filepath.Join(root, "sub"), 0o700))
	for dir, value := range map[string]string{root: "outer", filepath.Join(root, "sub"): "inner"} {
		contractcheck.FailErr(t, "write script", os.WriteFile(filepath.Join(dir, "unit"), []byte("printf '"+value+"\\n'\n"), 0o600))
		contractcheck.FailErr(t, "write match", os.WriteFile(filepath.Join(dir, value+".txt"), []byte(value), 0o600))
	}
	tc := gitProgramContext(root)
	tc.Identity.Agent = "implement"
	for _, read := range []struct{ name, action, child, parent string }{
		{"source", "source ./unit", "inner", "outer"},
		{"wildcard", `printf '%s\n' *.txt`, "inner.txt", "outer.txt"},
	} {
		for _, frame := range []struct{ name, program string }{
			{"subshell", "(cd sub && " + read.action + ")"},
			{"pipeline", "{ cd sub && " + read.action + "; } | cat"},
			{"substitution", `printf '%s\n' "$(cd sub && ` + read.action + `)"`},
		} {
			t.Run(read.name+"/"+frame.name, func(t *testing.T) {
				source := frame.program + "; " + read.action
				out, err := f.Invoke(t, source, tc)
				contractcheck.FailErr(t, source, err)
				if out.State != "completed" || out.Status != 0 || out.Stdout != read.child+"\n"+read.parent+"\n" {
					t.Fatalf("%s: stdout=%q stderr=%q stop=%s refusal=%+v", source, out.Stdout, out.Stderr, out.StopCode, out.Refusal)
				}
			})
		}
	}
}

func TestNestedCommandsUseTheChildDirectory(t *testing.T) {
	const bisect = "git bisect start HEAD HEAD~2 && git bisect run rm marker && git bisect reset"
	for _, action := range []string{"rm marker", "env rm marker", "timeout 30 rm marker", "nohup rm marker", "echo marker | xargs rm", "env timeout 30 rm marker", "find marker -exec rm marker \\;", bisect} {
		for _, frame := range []struct{ name, program string }{
			{"subshell", "(cd sub && " + action + ")"},
			{"pipeline", "{ cd sub && " + action + "; } | cat"},
			{"job", "{ cd sub && " + action + "; } & wait"},
		} {
			t.Run(action+"/"+frame.name, func(t *testing.T) {
				var f *toolfixture.ProgramFixture
				var opener *countingWindowOpener
				if action == bisect {
					f, opener = windowProgramRepo(t)
				} else {
					f = toolfixture.NewProgramFixture(t)
				}
				root := f.Seed.Dir
				sub := filepath.Join(root, "sub")
				contractcheck.FailErr(t, "create child directory", os.Mkdir(sub, 0o700))
				for dir, value := range map[string]string{root: "outer", sub: "inner"} {
					contractcheck.FailErr(t, "write marker", os.WriteFile(filepath.Join(dir, "marker"), []byte(value), 0o600))
				}
				tc := gitProgramContext(root)
				tc.Identity.Agent = "implement"
				if opener != nil {
					tc.Source.Commands = opener
				}
				out, err := f.Invoke(t, frame.program, tc)
				contractcheck.FailErr(t, "run nested operation", err)
				got, outerErr := os.ReadFile(filepath.Join(root, "marker"))
				_, innerErr := os.Stat(filepath.Join(sub, "marker"))
				if out.Status != 0 || out.Refusal != nil || outerErr != nil || string(got) != "outer" || !errors.Is(innerErr, os.ErrNotExist) {
					t.Fatalf("status=%d refusal=%+v stderr=%q outer=%q err=%v inner=%v", out.Status, out.Refusal, out.Stderr, got, outerErr, innerErr)
				}
			})
		}
	}
}
