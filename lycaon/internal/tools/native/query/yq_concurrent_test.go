package query

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

const yqConcurrentInput = "base: &b {k: 1, s: \"a,b\"}\nuse:\n  <<: *b\n  k: 2\n---\nbase: &b {k: 3, s: x}\nuse: *b\n"

// yqConcurrentRuns differ in every setting that the library could keep for a
// whole process: formats, their preferences, the parsed expression and memory.
var yqConcurrentRuns = [][]string{
	{"yq", "."},
	{"yq", "ea", "[.]"},
	{"yq", "-o", "json", "-I", "0", "explode(.)"},
	{"yq", "-o", "json", "-I", "4", ".base"},
	{"yq", "-o", "props", "explode(.)"},
	{"yq", "-P", "-I", "6", ".use"},
	{"yq", "-N", ".base.s | split(\",\")"},
	{"yq", "-r=false", ".base.s"},
	{"yq", "-0", ".base.k"},
	{"yq", ".base.s |= envsubst(ne, nu)"},
	{"yq", ".base.s |= envsubst"},
	{"yq", ".base | to_yaml(8)"},
	{"yq", "\"\\(.base.k) \\(.base)\""},
	{"yq", ".base.k[500000000]"},
	{"yq", "[1] | .[500000000]"},
	{"jq", "--yaml-input", "-c", ".base"},
}

func newMeteredHarness(t *testing.T, bytes int64) *harness {
	t.Helper()
	h := newHarness(t, nil)
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: bytes, State: bytes})
	testutil.FailErr(t, "account for the command", err)
	h.owners.Revisions.Memory = memory
	return h
}

type yqEnding struct {
	stdout, stderr, err string
	status              int
}

func endingOf(r run) yqEnding {
	ending := yqEnding{stdout: r.stdout, stderr: r.stderr, status: r.result.Status}
	if r.err != nil {
		ending.err = r.err.Error()
	}
	return ending
}

// steppedInput gives one line at a time, and calls meanwhile before each.
type steppedInput struct {
	lines     []string
	meanwhile func()
}

func (s *steppedInput) Read(p []byte) (int, error) {
	s.meanwhile()
	if len(s.lines) == 0 {
		return 0, io.EOF
	}
	n := copy(p, s.lines[0])
	if s.lines[0] = s.lines[0][n:]; s.lines[0] == "" {
		s.lines = s.lines[1:]
	}
	return n, nil
}

type steppedOutput struct {
	bytes.Buffer
	meanwhile func()
}

func (s *steppedOutput) Write(p []byte) (int, error) {
	s.meanwhile()
	return s.Buffer.Write(p)
}

// A program that waits for its input or its reader leaves room for any other,
// and neither changes what the other does.
func TestYqProgramsDoNotAffectOneAnother(t *testing.T) {
	alone := make([]yqEnding, len(yqConcurrentRuns))
	for i, words := range yqConcurrentRuns {
		alone[i] = endingOf(newMeteredHarness(t, 32<<20).exec(yqConcurrentInput, words...))
	}
	for i, outer := range yqConcurrentRuns {
		h := newMeteredHarness(t, 32<<20)
		for j, inner := range yqConcurrentRuns {
			t.Run(strings.Join(outer, " ")+" around "+strings.Join(inner, " "), func(t *testing.T) {
				within := func() {
					if got := endingOf(h.exec(yqConcurrentInput, inner...)); got != alone[j] {
						t.Errorf("inner ended with %+v, alone with %+v", got, alone[j])
					}
				}
				input := &steppedInput{lines: strings.SplitAfter(yqConcurrentInput, "\n"), meanwhile: within}
				if got := endingOf(h.execStreams(input, &steppedOutput{meanwhile: within}, outer...)); got != alone[i] {
					t.Errorf("outer ended with %+v, alone with %+v", got, alone[i])
				}
			})
		}
	}
	t.Run("at the same time", func(t *testing.T) {
		var running sync.WaitGroup
		start := make(chan struct{})
		for i, words := range yqConcurrentRuns {
			h := newMeteredHarness(t, 32<<20)
			running.Go(func() {
				<-start
				for range 20 {
					if got := endingOf(h.exec(yqConcurrentInput, words...)); got != alone[i] {
						t.Errorf("%v ended with %+v, alone with %+v", words, got, alone[i])
					}
				}
			})
		}
		close(start)
		running.Wait()
	})
}
