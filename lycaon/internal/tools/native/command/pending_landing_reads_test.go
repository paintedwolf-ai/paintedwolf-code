package command_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// Pending-landing read tracking records only paths a prepared program declares
// as read targets (Write == false) or returns via SourceReads, never arbitrary
// command arguments.
func TestPendingLandingReadsComeFromDeclaredReadTargetsAndSourceReads(t *testing.T) {
	cases := []struct {
		name      string
		cmd       string
		wantReads []string
	}{
		{
			name:      "cat reads file",
			cmd:       "cat site/index.html",
			wantReads: []string{"site/index.html"},
		},
		{
			name:      "grep searches folder not pattern",
			cmd:       "grep -r site/index.html other",
			wantReads: []string{"other"},
		},
		{
			name:      "grep searches landed folder",
			cmd:       "grep -r hello site",
			wantReads: []string{"site", "site/index.html"},
		},
		{
			name:      "echo of landed name records nothing",
			cmd:       "echo site/index.html",
			wantReads: nil,
		},
		{
			name:      "rm of landed file is a write not a read",
			cmd:       "rm site/index.html",
			wantReads: nil,
		},
		{
			name:      "pipe reading file records read",
			cmd:       "cat site/index.html | grep hello",
			wantReads: []string{"site/index.html"},
		},
		{
			name:      "pipe echoing name records nothing",
			cmd:       "echo site/index.html | wc -l",
			wantReads: nil,
		},
		{
			name:      "external program records nothing",
			cmd:       "external -- /bin/echo site/index.html",
			wantReads: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var programOut *tools.ToolInvocationOut
			f := programtest.New(t, programtest.Options{
				Context: func(_ string, tctx *tools.ToolContext) {
					tctx.Host.RecordRequestsInto = func(out *tools.ToolInvocationOut) *shell.RecordRequestHost {
						programOut = out
						out.MarkPendingLanding()
						return nil
					}
				},
			})
			testutil.FailErr(t, "mkdir site", os.MkdirAll(filepath.Join(f.Dir, "site"), 0o755))
			testutil.FailErr(t, "mkdir other", os.MkdirAll(filepath.Join(f.Dir, "other"), 0o755))
			testutil.FailErr(t, "write site/index.html", os.WriteFile(filepath.Join(f.Dir, "site", "index.html"), []byte("hello world\n"), 0o644))
			testutil.FailErr(t, "write other/a.txt", os.WriteFile(filepath.Join(f.Dir, "other", "a.txt"), []byte("plain\n"), 0o644))

			tool := &command.CommandTool{Runner: hostcmd.NewRunner(), Programs: f.Runtime, Boundary: f.Boundary, Background: f.Background}
			_, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": tc.cmd}, tool.Run)
			testutil.FailErr(t, "run "+tc.cmd, err)

			if programOut == nil {
				t.Fatalf("%s: programOut was not bound", tc.cmd)
			}
			got := programOut.ReadsAfterPendingLanding()
			slices.Sort(got)
			want := slices.Clone(tc.wantReads)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: ReadsAfterPendingLanding() = %v, want %v", tc.cmd, got, want)
			}
		})
	}
}
