//go:build darwin || linux

package exec

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

type lockedOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *lockedOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *lockedOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// Whatever a command's programs wrote until its session ended is in its output,
// however it ends and whatever they do about that.
//
//nolint:tparallel // It sets a process-wide config directory.
func TestOutputHoldsAllThatWasWrittenBeforeTheEnd(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	// The child notes each line once its write has succeeded.
	const writes = `n=0; while :; do n=$((n+1)); echo "line $n." && echo "line $n." >> "$NOTED"; sleep 0.02; done`
	children := map[string]string{
		"does nothing special":    `(` + writes + `) &`,
		"has a group of its own":  `set -m; (` + writes + `) & set +m;`,
		"writes when told to end": `(trap 'for m in 1 2 3 4 5; do echo "late $m."  && echo "late $m." >> "$NOTED"; sleep 0.1; done; exit' TERM; ` + writes + `) &`,
		"does not obey":           `(trap '' TERM; ` + writes + `) &`,
	}
	leaders := map[string]struct {
		script string
		stop   bool
	}{
		"exits with 0":         {script: `exit 0`},
		"exits with 3":         {script: `exit 3`},
		"is ended by a signal": {script: `kill -9 $$`},
		"is stopped":           {script: `wait`, stop: true},
	}
	surfaces := map[string]func(ctx context.Context, script string, opts ExecOpts, out io.Writer) error{
		"foreground": func(ctx context.Context, script string, opts ExecOpts, out io.Writer) error {
			opts.Stdout = out
			opts.NoTimeout = true
			_, err := RunPipeline(ctx, []Stage{{Name: "/bin/bash", Args: []string{"-c", script}}}, opts)
			return err
		},
		"background": func(ctx context.Context, script string, opts ExecOpts, out io.Writer) error {
			opts.NoTimeout = true
			job, err := StartPipelineAsync(context.WithoutCancel(ctx), []Stage{{Name: "/bin/bash", Args: []string{"-c", script}}}, opts, out, out)
			if err != nil {
				return err
			}
			stop := context.AfterFunc(ctx, job.Kill)
			defer stop()
			_, err = job.Wait()
			return err
		},
		"terminal": func(ctx context.Context, script string, opts ExecOpts, out io.Writer) error {
			session, err := StartPTY(context.WithoutCancel(ctx), "/bin/bash", []string{"-c", script}, PTYOpts{Launch: opts.Launch, Dir: opts.Dir, InlineEnv: opts.InlineEnv, NoTimeout: true})
			if err != nil {
				return err
			}
			stop := context.AfterFunc(ctx, session.Kill)
			defer stop()
			_, _ = io.Copy(out, session)
			return session.Close()
		},
	}
	for surface, run := range surfaces {
		for _, confined := range []bool{true, false} {
			for leader, end := range leaders {
				if !confined && !end.stop {
					continue // its programs go on, and so does their output
				}
				for child, start := range children {
					t.Run(fmt.Sprintf("%s/confined %t/the shell %s/a child that %s", surface, confined, leader, child), func(t *testing.T) {
						t.Parallel()
						dir := t.TempDir()
						noted := filepath.Join(dir, "noted")
						c := &confine.Confinement{Roots: []string{dir}, Network: confine.NetworkDeny, HostExecution: !confined}
						opts := ExecOpts{
							Launch:    AgentLaunch(LaunchAgentCommand, "output fixture", c).WithPathAuthority(confine.NativeLaunchPaths(dir)),
							Dir:       dir,
							InlineEnv: map[string]string{"NOTED": noted},
						}
						script := start + ` while ! [ -s "$NOTED" ]; do sleep 0.01; done; ` + end.script
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						var out lockedOutput
						started := time.Now()
						if end.stop {
							go func() {
								for {
									if held, err := os.ReadFile(noted); err == nil && len(held) > 0 {
										cancel()
										return
									}
									time.Sleep(10 * time.Millisecond)
								}
							}()
						}
						err := run(ctx, script, opts, &out)
						took := time.Since(started)
						raw, readErr := os.ReadFile(noted)
						testutil.FailErr(t, "read what the child noted", readErr)
						var lost []string
						lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
						for _, line := range lines {
							if !strings.Contains(out.String(), line) {
								lost = append(lost, line)
							}
						}
						t.Logf("MEASURE took %v, err %v, noted %d (last %q), lost %d", took.Round(100*time.Millisecond), err, len(lines), lines[len(lines)-1], len(lost))
						if len(lost) != 0 {
							t.Errorf("%d of %d lines written are missing, first %q", len(lost), len(lines), lost[0])
						}
					})
				}
			}
		}
	}
}
