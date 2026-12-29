package commandprogram

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type closeCheckingInput struct {
	reader *strings.Reader
	closed bool
}

func (c *closeCheckingInput) Read(p []byte) (int, error) {
	if c.closed {
		return 0, os.ErrClosed
	}
	return c.reader.Read(p)
}

func (c *closeCheckingInput) Close() error {
	c.closed = true
	return nil
}

type closeCheckingInputOwner struct {
	inputs map[string]*closeCheckingInput
}

func (o *closeCheckingInputOwner) OpenInput(_ context.Context, destination InputDestination) (io.ReadCloser, error) {
	in, ok := o.inputs[destination.Target.Value]
	if !ok {
		return nil, errors.New("no such input")
	}
	return in, nil
}

type stdinClosingDispatch struct {
	Dispatch
	sawCloser bool
}

func (d *stdinClosingDispatch) Invoke(ctx context.Context, request OperationRequest, streams Streams) (CallOutcome, error) {
	if streams.Input != nil && !IsNullInput(streams.Input) {
		if _, ok := streams.Input.(io.Closer); ok {
			d.sawCloser = true
		}
	}
	return d.Dispatch.Invoke(ctx, request, streams)
}

func TestRedirectedLoopInputSurvivesChildClosingStdin(t *testing.T) {
	f := newEvalFixture(t)
	in := &closeCheckingInput{reader: strings.NewReader("one\ntwo\nthree\n")}
	f.log.bindings.Input = &closeCheckingInputOwner{inputs: map[string]*closeCheckingInput{"lines.txt": in}}
	dispatch := &stdinClosingDispatch{Dispatch: f.ports.Dispatch}
	f.ports.Dispatch = dispatch
	out, err := f.run(t, t.Context(), "while read -r line; do echo \"$line\"; done < lines.txt")
	if err != nil || out.Stop != nil || out.Status != 0 {
		t.Fatalf("out=%+v error=%v", out, err)
	}
	if dispatch.sawCloser {
		t.Fatal("borrowed redirected input exposed io.Closer to child command")
	}
	if got := f.stdout.String(); got != "one\ntwo\nthree\n" {
		t.Fatalf("stdout=%q, want %q", got, "one\ntwo\nthree\n")
	}
	if !in.closed {
		t.Fatal("descriptor scope did not close redirected input on exit")
	}
}

func TestDeferredDescriptorsExcludeContainingSubstitution(t *testing.T) {
	f := newEvalFixture(t)
	out, err := f.run(t, t.Context(), "echo $(echo value) > out; echo $(fail 1) > absent; echo $?")
	if err != nil || out.Stop != nil || f.stdout.String() != "1\n" {
		t.Fatalf("out=%+v stdout=%q error=%v", out, f.stdout.String(), err)
	}
	if f.publication.published["out"] != "value\n" {
		t.Fatalf("published=%v", f.publication.published)
	}
	if _, exists := f.publication.published["absent"]; exists {
		t.Fatalf("prevented containing command published: %v", f.publication.published)
	}
}

func TestDeferredDescriptorLivesThroughBackgroundChildren(t *testing.T) {
	for _, command := range []string{"echo late", "fail 1"} {
		t.Run(command, func(t *testing.T) {
			f := newEvalFixture(t)
			out, err := f.run(t, t.Context(), "{ "+command+" & } > out; echo foreground")
			if err != nil || out.Stop != nil || f.stdout.String() != "foreground\n" {
				t.Fatalf("out=%+v stdout=%q error=%v", out, f.stdout.String(), err)
			}
			if len(f.publication.published) != 0 {
				t.Fatalf("published before child completed: %v", f.publication.published)
			}
			result, err := f.jobs.runs[0](context.Background(), Streams{Input: NullInput(), Output: io.Discard, Error: io.Discard})
			testutil.FailErr(t, "run the queued child", err)
			if command == "echo late" && (result.Status != 0 || f.publication.published["out"] != "late\n") {
				t.Fatalf("result=%+v published=%v", result, f.publication.published)
			}
			if command == "fail 1" && (result.Status != 1 || len(f.publication.published) != 0 || len(f.publication.abandoned) != 1) {
				t.Fatalf("result=%+v published=%v abandoned=%v", result, f.publication.published, f.publication.abandoned)
			}
		})
	}
}

type failingReadCloser struct {
	prefix *strings.Reader
	err    error
	closed bool
}

func (r *failingReadCloser) Read(p []byte) (int, error) {
	if r.prefix.Len() > 0 {
		return r.prefix.Read(p)
	}
	return 0, r.err
}

func (r *failingReadCloser) Close() error { r.closed = true; return nil }

type singleInputOpener struct {
	name string
	in   io.ReadCloser
}

func (o singleInputOpener) OpenInput(_ context.Context, dest InputDestination) (io.ReadCloser, error) {
	if dest.Target.Value != o.name {
		return nil, errors.New("unexpected input")
	}
	return o.in, nil
}

type realExternalCatDispatch struct {
	Dispatch
}

func (d realExternalCatDispatch) Launch(ctx context.Context, request OperationRequest, streams Streams) (CallOutcome, error) {
	if request.StreamPreparation != nil {
		var err error
		streams, err = request.StreamPreparation.PrepareStreams(ctx)
		if err != nil {
			var failure toolcontract.ProducerFailure
			if errors.As(err, &failure) {
				return Produced(failure.ProducerResult(), err)
			}
			return Produced(toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err)
		}
	}
	stdin := streams.Input
	if osIn, ok := streams.Input.(OSFileInput); ok {
		file, err := osIn.MaterializeOSFile()
		if err != nil {
			return Produced(toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err)
		}
		stdin = file
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", "cat")
	cmd.Stdin = stdin
	cmd.Stdout = streams.Output
	cmd.Stderr = streams.Error
	if err := cmd.Run(); err != nil {
		return Produced(toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err)
	}
	return Produced(toolcontract.ProducerResult{
		Status:              0,
		Terminal:            toolcontract.ProducerCompleted,
		Complete:            true,
		PublicationEligible: true,
		EffectCertainty:     toolcontract.EffectAttempted,
		Evidence: toolcontract.OperationEvidence{
			Owner:    "external",
			OwnerRef: "cat",
			Kind:     "process",
		},
	}, nil)
}

func TestExternalDrainOfFailingRedirectedInputDoesNotPublishOrSucceed(t *testing.T) {
	wantEvidence := toolcontract.OperationEvidence{
		Owner:    "external",
		OwnerRef: "cat",
		Kind:     "process",
	}
	cases := []struct {
		name   string
		script string
	}{
		{
			name:   "same statement redirects",
			script: "external -- cat < failing.txt > dest.txt",
		},
		{
			name:   "inherited input from enclosing group",
			script: "{ external -- cat > dest.txt; } < failing.txt",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvalFixture(t)
			f.publication.published = map[string]string{"dest.txt": "original\n"}
			boom := errors.New("disk read failed")
			in := &failingReadCloser{prefix: strings.NewReader("prefix\n"), err: boom}
			f.log.bindings.Input = singleInputOpener{name: "failing.txt", in: in}
			f.ports.Dispatch = realExternalCatDispatch{Dispatch: f.ports.Dispatch}

			out, err := f.run(t, t.Context(), tc.script)
			if in.prefix.Len() != 0 {
				t.Fatalf("prefix remaining = %d, want 0 (external cat must have drained the prefix)", in.prefix.Len())
			}
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want %v (out=%+v)", err, boom, out)
			}
			if out.Status == 0 {
				t.Fatalf("status = 0, want nonzero failure (out=%+v)", out)
			}
			var foundChild bool
			for _, child := range out.Children {
				if child.Command != "external" {
					continue
				}
				foundChild = true
				if child.Result.Status != 0 || child.Result.Terminal != toolcontract.ProducerCompleted {
					t.Fatalf("child receipt status/terminal = %d/%s, want 0/completed", child.Result.Status, child.Result.Terminal)
				}
				if child.Result.EffectCertainty != toolcontract.EffectAttempted {
					t.Fatalf("child receipt effect certainty = %s, want attempted", child.Result.EffectCertainty)
				}
				if child.Result.Evidence != wantEvidence {
					t.Fatalf("child receipt evidence = %+v, want %+v", child.Result.Evidence, wantEvidence)
				}
			}
			if !foundChild {
				t.Fatalf("missing external child receipt in %+v", out.Children)
			}
			if got := f.publication.published["dest.txt"]; got != "original\n" {
				t.Fatalf("dest.txt = %q, want unchanged %q", got, "original\n")
			}
			if !slices.Contains(f.publication.abandoned, "dest.txt") {
				t.Fatalf("abandoned = %v, want dest.txt", f.publication.abandoned)
			}
			if !in.closed {
				t.Fatal("failing redirected input was not closed")
			}
		})
	}
}
