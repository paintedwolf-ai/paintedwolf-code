package commandprogram

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestEvaluateFileDescriptorDuplicationAndOrdering(t *testing.T) {
	cases := []struct {
		name    string
		program string
		stdout  string
		stderr  string
		status  int
	}{
		{"trailing >&2", "echo err >&2", "", "err\n", 0},
		{"trailing 1>&2", "echo err 1>&2", "", "err\n", 0},
		{"leading >&2", ">&2 echo err", "", "err\n", 0},
		{"middle >&2", "echo >&2 err", "", "err\n", 0},
		{">&2 bypasses pipe", "echo err >&2 | cat", "", "err\n", 0},
		{"2>&1 into pipe", "echo err 2>&1 1>&2 | cat", "err\n", "", 0},
		{"swap stdout and stderr via fd 3", "{ echo out; echo err >&2; } 3>&1 1>&2 2>&3", "err\n", "out\n", 0},
		{"duplicate input fd 3<&0 and 0<&3", "cat 3< input.txt 0<&3", "from file\n", "", 0},
		{"read lines via custom fd 3", "{ read -r a <&3; echo got:$a; } 3< input.txt", "got:from file\n", "", 0},
		{"write via custom fd 4", "{ echo via4 >&4; } 4>&1", "via4\n", "", 0},
		{"unopened descriptor fails ordinary status 1", "echo hi 1>&9; echo status=$?", "status=1\n", "", 0},
		{"wrong direction descriptor fails ordinary status 1", "{ echo hi 1<&3; echo status=$?; } 3>&1", "status=1\n", "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newEvalFixture(t)
			var stderr bytes.Buffer
			f.ports.Streams.Error = &stderr
			out, err := f.run(t, t.Context(), c.program)
			if err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			if f.stdout.String() != c.stdout || stderr.String() != c.stderr || out.Status != c.status {
				t.Fatalf("stdout=%q stderr=%q status=%d, want stdout=%q stderr=%q status=%d", f.stdout.String(), stderr.String(), out.Status, c.stdout, c.stderr, c.status)
			}
		})
	}
}

func TestEvaluateArithmeticCommandsAndLoops(t *testing.T) {
	f := newEvalFixture(t)
	program := `
((1 + 2))
echo s1=$?
((1 - 1))
echo s2=$?
((i = 0))
while ((i < 3)); do
	echo iter=$i
	((i++))
done
((a = 2, b = ++a * 3, b += 1))
echo a=$a b=$b
`
	out, err := f.run(t, t.Context(), program)
	if err != nil || out.Status != 0 {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	want := []string{"echo s1=0", "echo s2=1", "echo iter=0", "echo iter=1", "echo iter=2", "echo a=3 b=10"}
	if got := f.log.argv(); !slices.Equal(got, want) {
		t.Fatalf("dispatched %q, want %q", got, want)
	}
}

func TestEvaluateIndexedArraysAndParameterSlices(t *testing.T) {
	f := newEvalFixture(t)
	program := `
arr=(alpha "beta gamma" delta)
arr+=(epsilon)
arr[1]="BETA GAMMA"
echo count=${#arr[@]} len1=${#arr[1]} first=${arr[0]}
for item in "${arr[@]}"; do
	echo "item:$item"
done
echo "star:${arr[*]}"
echo "slice:${arr[@]:1:2}"
word=abcdef
echo "str:${word:1:3}:${word: -2}:${word:1:-1}"
s="a/b/c"
echo " ops:${s//\//-}:${s#*/}:${s%/*}"
f() {
	echo "pos:${@:2:2}"
}
f one two three four
`
	out, err := f.run(t, t.Context(), program)
	if err != nil || out.Status != 0 {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	want := []string{
		"echo count=4 len1=10 first=alpha",
		"echo item:alpha",
		"echo item:BETA GAMMA",
		"echo item:delta",
		"echo item:epsilon",
		"echo star:alpha BETA GAMMA delta epsilon",
		"echo slice:BETA GAMMA delta",
		"echo str:bcd:ef:bcde",
		"echo  ops:a-b-c:b/c:a/b",
		"echo pos:two three",
	}
	if got := f.log.argv(); !slices.Equal(got, want) {
		t.Fatalf("dispatched %q, want %q", got, want)
	}
}

func TestEvaluateTrapExitRunsOnceAndPreservesStatus(t *testing.T) {
	t.Run("normal and explicit exit", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `trap 'echo cleanup $?' EXIT; echo body; ( echo sub ); exit 7; echo never`)
		if err != nil || out.Status != 7 || !out.Exited {
			t.Fatalf("out=%+v err=%v", out, err)
		}
		want := []string{"echo body", "echo sub", "echo cleanup 7"}
		if got := f.log.argv(); !slices.Equal(got, want) {
			t.Fatalf("dispatched %q, want %q", got, want)
		}
	})
	t.Run("errexit triggers exit trap", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `set -e; trap 'echo trapped $?' 0; echo start; grep z; echo never`)
		if err != nil || out.Status != 1 || !out.Exited {
			t.Fatalf("out=%+v err=%v", out, err)
		}
		want := []string{"echo start", "grep z", "echo trapped 1"}
		if got := f.log.argv(); !slices.Equal(got, want) {
			t.Fatalf("dispatched %q, want %q", got, want)
		}
	})
	t.Run("trap dash clears exit trap", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `trap 'echo cleanup' EXIT; trap - EXIT; echo done`)
		if err != nil || out.Status != 0 {
			t.Fatalf("out=%+v err=%v", out, err)
		}
		if got := f.log.argv(); !slices.Equal(got, []string{"echo done"}) {
			t.Fatalf("dispatched %q", got)
		}
	})
}

func TestEvaluateProcessSubstitutionStreamsConcurrentlyAndSettlesChildren(t *testing.T) {
	t.Run("multiple input process substitutions stream concurrently", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `cat <(echo left) <(echo right)`)
		if err != nil || out.Status != 0 || f.stdout.String() != "left\nright\n" {
			t.Fatalf("out=%+v stdout=%q err=%v", out, f.stdout.String(), err)
		}
		procSubstCount := 0
		for _, child := range out.Children {
			if child.Command == "<(" && child.Executed && child.Result.Status == 0 {
				procSubstCount++
			}
		}
		if procSubstCount != 2 {
			t.Fatalf("want 2 <( child receipts, got %d in %+v", procSubstCount, out.Children)
		}
	})
	t.Run("early consumer exit stops infinite producer cleanly", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `head -n 1 <(external -- yes); head -n 1 <(while true; do echo loop; done)`)
		if err != nil || out.Status != 0 || f.stdout.String() != "y\nloop\n" {
			t.Fatalf("out=%+v stdout=%q err=%v", out, f.stdout.String(), err)
		}
	})
	t.Run("successful statement cancels unread silent process substitution", func(t *testing.T) {
		f := newEvalFixture(t)
		holding := make(chan struct{})
		canceled := make(chan struct{})
		f.ports.Dispatch = &procSubstTestDispatch{
			Dispatch: f.ports.Dispatch,
			handlers: map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
				"readfirst": func(_ context.Context, req OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
					rc, err := openFirstProcSubst(req)
					if err != nil {
						return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
					}
					buf := make([]byte, len("first\n"))
					_, _ = io.ReadFull(rc, buf)
					<-holding
					_ = rc.Close()
					_, _ = streams.Output.Write(buf)
					return completedOutcome(0), nil
				},
				"hold": func(ctx context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
					close(holding)
					<-ctx.Done()
					close(canceled)
					return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
				},
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		out, err := f.run(t, ctx, `readfirst <(echo first; hold)`)
		if err != nil || out.Stop != nil || out.Status != 0 || f.stdout.String() != "first\n" {
			t.Fatalf("out=%+v stdout=%q err=%v", out, f.stdout.String(), err)
		}
		select {
		case <-canceled:
		default:
			t.Fatal("silent process substitution producer was not canceled after statement ended")
		}
	})
	t.Run("canceled unread process substitution still publishes redirected output", func(t *testing.T) {
		f := newEvalFixture(t)
		holding := make(chan struct{})
		canceled := make(chan struct{})
		f.ports.Dispatch = &procSubstTestDispatch{
			Dispatch: f.ports.Dispatch,
			handlers: map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
				"readfirst": func(_ context.Context, req OperationRequest, streams Streams) (toolcontract.ProducerResult, error) {
					rc, err := openFirstProcSubst(req)
					if err != nil {
						return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed}, err
					}
					buf := make([]byte, len("first\n"))
					_, _ = io.ReadFull(rc, buf)
					<-holding
					_ = rc.Close()
					_, _ = streams.Output.Write(buf)
					return completedOutcome(0), nil
				},
				"hold": func(ctx context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
					close(holding)
					<-ctx.Done()
					close(canceled)
					return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
				},
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		out, err := f.run(t, ctx, `readfirst <(echo first; hold) > out`)
		if err != nil || out.Stop != nil || out.Status != 0 {
			t.Fatalf("out=%+v err=%v", out, err)
		}
		if got := f.publication.published["out"]; got != "first\n" {
			t.Fatalf("published out = %q, want %q (abandoned=%v)", got, "first\n", f.publication.abandoned)
		}
		select {
		case <-canceled:
		default:
			t.Fatal("silent process substitution producer was not canceled")
		}
	})
	t.Run("endless producer closed early publishes redirected output", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `head -n 1 <(while true; do echo loop; done) > out`)
		if err != nil || out.Stop != nil || out.Status != 0 {
			t.Fatalf("out=%+v err=%v", out, err)
		}
		if got := f.publication.published["out"]; got != "loop\n" {
			t.Fatalf("published out = %q, want %q (abandoned=%v)", got, "loop\n", f.publication.abandoned)
		}
	})
	t.Run("refused producer in process substitution abandons redirected output", func(t *testing.T) {
		f := newEvalFixture(t)
		f.publication.published = map[string]string{"out": "seed\n"}
		f.ports.Dispatch = &procSubstTestDispatch{
			Dispatch: f.ports.Dispatch,
			handlers: map[string]func(context.Context, OperationRequest, Streams) (toolcontract.ProducerResult, error){
				"refuse": func(_ context.Context, _ OperationRequest, _ Streams) (toolcontract.ProducerResult, error) {
					return toolcontract.ProducerResult{
						Status:          2,
						Terminal:        toolcontract.ProducerRefused,
						StopCode:        policycode.CommandSyntaxUnsupported,
						EffectCertainty: toolcontract.EffectNone,
					}, errors.New("refused by policy")
				},
			},
		}
		out, err := f.run(t, t.Context(), `cat <(refuse) > out`)
		if err == nil || out.Stop == nil || out.Stop.Kind != StopAuthority {
			t.Fatalf("expected StopAuthority, got out=%+v err=%v", out, err)
		}
		if f.publication.published["out"] != "seed\n" || !slices.Contains(f.publication.abandoned, "out") {
			t.Fatalf("expected out abandoned and seed preserved: pub=%v abandoned=%v", f.publication.published, f.publication.abandoned)
		}
	})
	t.Run("output process substitution streams and publishes", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `echo streamed > >(cat > captured.txt)`)
		if err != nil || out.Status != 0 || f.publication.published["captured.txt"] != "streamed\n" {
			t.Fatalf("out=%+v published=%v err=%v", out, f.publication.published, err)
		}
	})
	t.Run("identity binding preserves literal /dev/fd paths and substring collisions", func(t *testing.T) {
		f := newEvalFixture(t)
		f.log.files["/dev/fd/63"] = "literal-fd-63\n"
		f.log.files["/dev/fd/6"] = "literal-fd-6\n"
		out, err := f.run(t, t.Context(), `cat /dev/fd/63 /dev/fd/6 <(echo real-subst)`)
		if err != nil || out.Status != 0 || f.stdout.String() != "literal-fd-63\nliteral-fd-6\nreal-subst\n" {
			t.Fatalf("out=%+v stdout=%q err=%v", out, f.stdout.String(), err)
		}
	})
	t.Run("embedded process substitution in option word preserves part identity", func(t *testing.T) {
		f := newEvalFixture(t)
		out, err := f.run(t, t.Context(), `echo from-option | grep --file=<(echo from-option); cat -- --file=<(echo operand-slice)`)
		if err != nil || out.Status != 0 || f.stdout.String() != "from-option\noperand-slice\n" {
			t.Fatalf("out=%+v stdout=%q err=%v", out, f.stdout.String(), err)
		}
	})
	t.Run("local operations under redirect settle process substitutions and release fds", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			program string
		}{
			{"export_under_redirect", `{ export V=<(echo from-export); } > out; echo "$V"`},
			{"test_expression_under_redirect", `{ [[ -n <(echo from-test) ]]; } > out`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newEvalFixture(t)
				out, err := f.run(t, t.Context(), tc.program)
				if err != nil || out.Stop != nil || out.Status != 0 {
					t.Fatalf("out=%+v err=%v", out, err)
				}
				settled := 0
				for _, child := range out.Children {
					if child.Command == "<(" && child.Executed {
						settled++
					}
				}
				if settled != 1 {
					t.Fatalf("settled <( receipts = %d, want 1 in %+v", settled, out.Children)
				}
			})
		}
		t.Run("export_under_redirect_releases_fd_for_next_statement", func(t *testing.T) {
			f := newEvalFixture(t)
			out, err := f.run(t, t.Context(), `{ export FIRST=<(echo one); } > out; export SECOND=<(echo two); echo "$FIRST:$SECOND"`)
			if err != nil || out.Stop != nil || out.Status != 0 {
				t.Fatalf("out=%+v err=%v", out, err)
			}
			if got := strings.TrimSpace(f.stdout.String()); got != "/dev/fd/63:/dev/fd/63" {
				t.Fatalf("allocated fds = %q, want /dev/fd/63:/dev/fd/63 (first fd leaked)", got)
			}
		})
	})
	t.Run("field parts and slice preserve /dev/fd/6 and /dev/fd/63 substitution identities", func(t *testing.T) {
		sub6 := NewProcessSubstitution("/dev/fd/6", "<(", func() (io.ReadCloser, bool) {
			return io.NopCloser(strings.NewReader("six")), true
		}, nil)
		sub63 := NewProcessSubstitution("/dev/fd/63", "<(", func() (io.ReadCloser, bool) {
			return io.NopCloser(strings.NewReader("sixty-three")), true
		}, nil)
		word := NewFieldWithParts("--file=/dev/fd/6:/dev/fd/63:/dev/fd/6:/dev/fd/63", Field{}.Span, []FieldPart{
			{Value: "--file=/dev/fd/6:/dev/fd/63:"},
			{Value: "/dev/fd/6", Substitution: sub6},
			{Value: ":"},
			{Value: "/dev/fd/63", Substitution: sub63},
		})
		sliced := word.SliceFrom(len("--file="))
		parts := sliced.Parts()
		if len(parts) != 4 || parts[0].Substitution != nil || parts[1].Substitution != sub6 || parts[2].Substitution != nil || parts[3].Substitution != sub63 {
			t.Fatalf("unexpected sliced parts: %+v", parts)
		}
		single := NewFieldWithParts("--file=/dev/fd/63", Field{}.Span, []FieldPart{
			{Value: "--file="},
			{Value: "/dev/fd/63", Substitution: sub63},
		}).SliceFrom(len("--file="))
		if single.ProcessSubstitution() != sub63 {
			t.Fatalf("expected sliced option value to carry sub63, got %+v", single.ProcessSubstitution())
		}
		bound, err := (CatalogBinder{}).Bind(catalogCommand(t, "grep"), Fields{
			{Value: "grep"},
			NewFieldWithParts("--file=/dev/fd/63", Field{}.Span, []FieldPart{
				{Value: "--file="},
				{Value: "/dev/fd/63", Substitution: sub63},
			}),
			{Value: "input.txt"},
		})
		if err != nil {
			t.Fatalf("Bind grep --file=<(...): %v", err)
		}
		opts := bound.Options("-f")
		if len(opts) != 1 || len(opts[0].Values) != 1 || opts[0].Values[0].ProcessSubstitution() != sub63 {
			t.Fatalf("expected bound grep -f option to preserve sub63, got %+v", opts)
		}
	})
}
