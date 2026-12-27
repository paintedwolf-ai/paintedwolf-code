package command

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func firstStatement(t *testing.T, source string) commandsurface.Statement {
	t.Helper()
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	testutil.FailErr(t, "catalog memory limits", err)
	memory, err := toolcontract.NewProgramMemory(limits)
	testutil.FailErr(t, "program memory", err)
	parsed, err := commandsurface.ParseAdmitted(context.Background(), memory, []byte(source), commandsurface.ParseOptions{})
	testutil.FailErr(t, "parse "+source, err)
	t.Cleanup(func() { _ = parsed.Close() })
	lease, err := parsed.SnapshotWithMemory(context.Background(), memory)
	testutil.FailErr(t, "snapshot "+source, err)
	t.Cleanup(func() { _ = lease.Close() })
	return lease.Plan.Statements[0]
}

func TestNohupOutputRedirectFindsOnlyLiteralNohupOut(t *testing.T) {
	for source, refused := range map[string]bool{
		"nohup ./server > nohup.out":         true,
		"nohup ./server >> ./logs/nohup.out": true,
		"nohup ./server 2> nohup.out":        true,
		"nohup ./server &> nohup.out":        true,
		"nohup ./server > server.log":        false,
		`nohup ./server > "$out"`:            false,
		"nohup ./server < nohup.out":         false,
		"nohup ./server":                     false,
	} {
		redirect, got := nohupOutputRedirect(firstStatement(t, source))
		if got != refused {
			t.Errorf("%q refused = %v, want %v", source, got, refused)
		}
		if got && !strings.Contains(source[redirect.Span.StartByte:redirect.Span.EndByte], "nohup.out") {
			t.Errorf("%q refusal spans %q", source, source[redirect.Span.StartByte:redirect.Span.EndByte])
		}
	}
}

func TestPrefixedCommandIsTheInnerArgv(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "catalog", err)
	specs := commandIndex(catalog)
	for _, tc := range []struct{ argv, inner string }{
		{"timeout -s KILL -k 1 5 go test ./...", "go test ./..."},
		{"timeout --preserve-status 0.5 sleep -5", "sleep -5"},
		{"timeout 5", ""},
		{"nohup ./server --port 8080", "./server --port 8080"},
		{"nohup -- ./server", "./server"},
	} {
		var argv commandprogram.Fields
		for _, word := range strings.Fields(tc.argv) {
			argv = append(argv, commandprogram.Field{Value: word})
		}
		spec := specs[argv[0].Value]
		bound, err := commandprogram.CatalogBinder{}.Bind(spec, argv)
		testutil.FailErr(t, "bind "+tc.argv, err)
		if got := strings.Join(prefixedCommand(spec.Name, bound).Values(), " "); got != tc.inner {
			t.Errorf("%q inner = %q, want %q", tc.argv, got, tc.inner)
		}
	}
}

func TestEnvironmentMapSplitsAtTheFirstEquals(t *testing.T) {
	got := environmentMap([]string{"A=1", "B=x=y", "C=", "malformed"})
	if len(got) != 3 || got["A"] != "1" || got["B"] != "x=y" || got["C"] != "" {
		t.Fatalf("environment = %v", got)
	}
}

// Each step runs the next armed callback while the child still holds stderr.
type prefixClock struct {
	fire func()
}

func (*prefixClock) Now() time.Time { return time.Unix(0, 0) }

func (c *prefixClock) AfterFunc(_ time.Duration, fire func()) func() bool {
	active := true
	c.fire = func() {
		if active {
			active = false
			fire()
		}
	}
	return func() bool {
		armed := active
		active = false
		return armed
	}
}

type heldChildStderr struct {
	duringWrite func()
	busy        bool
	lines       strings.Builder
}

func (w *heldChildStderr) Write(p []byte) (int, error) {
	if w.busy {
		// A second write would block the timer behind its own child.
		return 0, io.ErrShortWrite
	}
	if w.duringWrite != nil {
		w.busy = true
		w.duringWrite()
		w.busy = false
		w.duringWrite = nil
	}
	return w.lines.Write(p)
}

type timeoutChild struct {
	ctx     context.Context
	process bool
	signals []string
}

func (c *timeoutChild) RunNested(ctx context.Context, parent commandprogram.OperationRequest, _ commandprogram.Fields, _ map[string]string, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	c.ctx = ctx
	if c.process {
		defer parent.Process.Signals.Attach(func(sig commandprogram.Signal) bool {
			c.signals = append(c.signals, sig.Name)
			return true
		})()
	}
	_, err := io.WriteString(streams.Error, "child\n")
	if ctx.Err() != nil {
		return ownerFailure(ctx.Err()), ctx.Err()
	}
	return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, err
}

func TestVerboseTimeoutDeliversWhileChildHoldsStderr(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "load timeout command", err)
	const term = "timeout: sending signal TERM to command 'probe'\n"
	const kill = "timeout: sending signal KILL to command 'probe'\n"
	for _, tc := range []struct {
		name, lines string
		status      int
	}{
		{"external", term + kill, 124},
		{"native", term, 124},
		{"finished", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := &timeoutChild{process: tc.name == "external"}
			clock := &prefixClock{}
			stderr := &heldChildStderr{duringWrite: func() {
				if tc.status == 0 {
					return
				}
				clock.fire()
				if !child.process && child.ctx.Err() == nil {
					t.Error("native child still live while writing after expiry")
				}
				if child.process {
					clock.fire()
					if got := strings.Join(child.signals, " "); got != "TERM KILL" {
						t.Errorf("signals while writing = %q", got)
					}
				}
			}}
			request := commandprogram.OperationRequest{Argv: valueFields(strings.Fields("timeout -v -k 2 1 probe")), Nested: child}
			timeout := timeoutBuiltin(commandIndex(catalog)["timeout"], clock)
			result, err := timeout.Invoke(t.Context(), request, commandprogram.Streams{Error: stderr})
			testutil.FailErr(t, "run verbose timeout", err)
			clock.fire()
			if result.Status != tc.status || stderr.lines.String() != "child\n"+tc.lines {
				t.Fatalf("status=%d stderr=%q, want %d and %q", result.Status, stderr.lines.String(), tc.status, "child\n"+tc.lines)
			}
		})
	}
}
