package toolhost

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

const (
	keptPageURL   = "https://pages.example.test/spec"
	keptSearchURL = "https://search.example.test/hit"
)

// keptResultFixture has two kept results with their origins on record, and one
// project file that came from nowhere else.
type keptResultFixture struct {
	*programtest.Fixture
	python *portablePythonRunner
}

func newKeptResultFixture(t *testing.T) keptResultFixture {
	t.Helper()
	f := newComposedProgramFixture(t)
	testutil.FailErr(t, "create results folder", os.MkdirAll(filepath.Join(f.OutputDir, "results"), 0o700))
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(f.Dir, "local.txt"), []byte("local words\n"), 0o600))
	store := sessionstore.NewSQL(f.Database).Evidence
	for name, source := range map[string]string{"page.txt": keptPageURL, "search.json": keptSearchURL} {
		_, err := store.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{
			SessionID: f.Session, ChatSessionID: f.Session, ProjectDir: f.Dir,
		}, evidence.ProgramHTTPProvenance{SourceTool: "fetch_url", ObservedURLs: []string{source}, CustodyPaths: []string{"@output/results/" + name}})
		testutil.FailErr(t, "record origin of "+name, err)
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(f.OutputDir, "results", name), []byte("outside words\n"), 0o600))
	}
	runner := &portablePythonRunner{boundary: f.Boundary, programs: f.Runtime}
	f.Runtime.PortablePython = runner
	testutil.FailErr(t, "register command", f.Runtime.Registry.Register("command",
		(&command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Programs: f.Runtime}).Run))
	return keptResultFixture{Fixture: f, python: runner}
}

func (f keptResultFixture) command(t *testing.T, source string) {
	t.Helper()
	raw, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": source}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
	})
	testutil.FailErr(t, "run "+source, err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode outcome", json.Unmarshal([]byte(raw), &out))
	if out.State != "completed" || out.Status != 0 {
		t.Fatalf("%s: state %s, status %d, stop %s, stderr %s", source, out.State, out.Status, out.StopCode, out.Stderr)
	}
}

// origins reads the record as a later process does, from the database alone.
func (f keptResultFixture) origins(t *testing.T, path string) []string {
	t.Helper()
	urls, err := sessionstore.NewSQL(f.Database).Evidence.ExternalCustodyURLsForPaths(t.Context(), f.Session, f.Dir, []string{path})
	testutil.FailErr(t, "read origin of "+path, err)
	slices.Sort(urls)
	return urls
}

func (f keptResultFixture) assertOrigins(t *testing.T, path string, want ...string) {
	t.Helper()
	if got := f.origins(t, path); !slices.Equal(got, want) {
		t.Errorf("origins of %s = %v, want %v", path, got, want)
	}
}

func TestShellCopiesOfAKeptResultHaveItsOrigin(t *testing.T) {
	f := newKeptResultFixture(t)
	for _, tc := range []struct {
		source, path string
		want         []string
	}{
		{`cp "$output/results/page.txt" "$scratch/copied.txt"`, "@scratch/copied.txt", []string{keptPageURL}},
		{`cp "$output/results/page.txt" copied.txt`, "copied.txt", []string{keptPageURL}},
		{`mv copied.txt moved.txt`, "moved.txt", []string{keptPageURL}},
		{`cat "$output/results/page.txt" > printed.txt`, "printed.txt", []string{keptPageURL}},
		{`cat "$output/results/page.txt" | tr a-z A-Z > piped.txt`, "piped.txt", []string{keptPageURL}},
		{`cat local.txt "$output/results/page.txt" "$output/results/search.json" > joined.txt`, "joined.txt", []string{keptPageURL, keptSearchURL}},
		{`cp local.txt local-copy.txt`, "local-copy.txt", nil},
	} {
		f.command(t, tc.source)
		f.assertOrigins(t, tc.path, tc.want...)
	}
}

// A result may be as large as the store takes, and cp gives it a name that lasts.
func TestTheLargestKeptResultCanBeCopied(t *testing.T) {
	f := newKeptResultFixture(t)
	largest := bytes.Repeat([]byte("sixteen bytes..\n"), tooloutput.DefaultMaxSpillFileBytes/16)
	testutil.FailErr(t, "write the largest result", os.WriteFile(filepath.Join(f.OutputDir, "results", "page.txt"), largest, 0o600))
	for source, target := range map[string]string{
		`cp "$output/results/page.txt" "$scratch/largest.txt"`: filepath.Join(f.ScratchDir, "largest.txt"),
		`cp "$output/results/page.txt" largest.txt`:            filepath.Join(f.Dir, "largest.txt"),
	} {
		f.command(t, source)
		got, err := os.ReadFile(target)
		testutil.FailErr(t, "read the copy", err)
		if !bytes.Equal(got, largest) {
			t.Fatalf("%s copied %d bytes, want %d", source, len(got), len(largest))
		}
	}
}

func TestPythonCopiesOfAKeptResultHaveItsOrigin(t *testing.T) {
	image, err := portablepython.DiscoverImageDir()
	if err != nil && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" && os.Getenv(portablepython.EnvImageDir) == "" {
		t.Skip("staged portable Python image unavailable")
	}
	testutil.FailErr(t, "discover Python runtime", err)
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ImageDir: image, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "create Python service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close Python service", svc.Close(context.WithoutCancel(t.Context()))) })

	f := newKeptResultFixture(t)
	f.python.SetService(svc)
	const read = "import os\nout = os.environ['output'] + '/results/'\n"
	for _, tc := range []struct {
		name, code, path string
		want             []string
	}{
		{"write", read + "open('NAME', 'w').write(open(out + 'page.txt').read().upper())", "NAME", []string{keptPageURL}},
		{"scratch", read + "open(os.environ['scratch'] + '/NAME', 'w').write(open(out + 'page.txt').read())", "@scratch/NAME", []string{keptPageURL}},
		{"several", read + "open('NAME', 'w').write(open('local.txt').read() + open(out + 'page.txt').read() + open(out + 'search.json').read())", "NAME", []string{keptPageURL, keptSearchURL}},
		{"rename", read + "open('NAME.tmp', 'w').write(open(out + 'page.txt').read())\nos.rename('NAME.tmp', 'NAME')", "NAME", []string{keptPageURL}},
		{"stat", read + "os.stat(out + 'page.txt')\nopen('NAME', 'w').write(open('local.txt').read())", "NAME", nil},
	} {
		for _, direct := range []bool{true, false} {
			name := tc.name + map[bool]string{true: "-direct.txt", false: "-program.txt"}[direct]
			fill := func(text string) string { return strings.ReplaceAll(text, "NAME", name) }
			if direct {
				out := f.runPython(t, fill(tc.code))
				if (out.RetrievedFrom != "") != (len(tc.want) > 0) {
					t.Errorf("%s: reply came from %q, want outside sources: %v", name, out.RetrievedFrom, tc.want)
				}
			} else {
				testutil.FailErr(t, "write script", os.WriteFile(filepath.Join(f.Dir, "step.py"), []byte(fill(tc.code)), 0o600))
				f.command(t, "export output scratch; python3 step.py")
			}
			f.assertOrigins(t, fill(tc.path), tc.want...)
		}
	}
}

func (f keptResultFixture) runPython(t *testing.T, code string) *tools.ToolInvocationOut {
	t.Helper()
	out := &tools.ToolInvocationOut{}
	raw, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": code}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Effects.Out = out
		return f.python.Run(ctx, args, tc)
	})
	testutil.FailErr(t, "run Python", err)
	var resp portablepython.ToolResponse
	testutil.FailErr(t, "decode Python response", json.Unmarshal([]byte(raw), &resp))
	if resp.ExitCode != 0 || !resp.CleanCompletion {
		t.Fatalf("Python failed: exit %d, stderr %s", resp.ExitCode, resp.Stderr)
	}
	return out
}
