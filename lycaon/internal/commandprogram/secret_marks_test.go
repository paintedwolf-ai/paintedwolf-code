package commandprogram

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// However its parts fall, a stream with marks reads as the same text with
// references, and a command that computes on it gets nothing of a mark.
func TestMarksLeaveAStreamWhole(t *testing.T) {
	marks := NewSecretMarks()
	reference := secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd")
	public := "{a {{b " + reference + "{" + reference + "}} {{paintedwolf-"
	marked := marks.Mark(public)
	if marked == public || len(marked) != len(public) || secretmatch.ContainsReferenceToken(marked) {
		t.Fatalf("marked text = %q", marked)
	}
	for cut := range len(marked) + 1 {
		var out bytes.Buffer
		w := marks.PublicWriter(&out)
		for _, part := range []string{marked[:cut], marked[cut:]} {
			if n, err := io.WriteString(w, part); err != nil || n != len(part) {
				t.Fatalf("cut %d: wrote %d, %v", cut, n, err)
			}
		}
		if err := w.Close(); err != nil || out.String() != public {
			t.Fatalf("cut %d: %q, %v", cut, out.String(), err)
		}
		refusal := errors.New("refused")
		in := io.MultiReader(strings.NewReader(marked[:cut]), strings.NewReader(marked[cut:]))
		got, err := io.ReadAll(marks.GuardInput(Streams{Input: in}, refusal).Input)
		if !errors.Is(err, refusal) || !strings.HasPrefix("{a {{b ", string(got)) {
			t.Fatalf("cut %d: guarded command read %q, %v", cut, got, err)
		}
	}
	plain := "{{paintedwolf-marked:0 {{ }} " + strings.Repeat("{", 200)
	got, err := io.ReadAll(marks.GuardInput(Streams{Input: iotest.OneByteReader(strings.NewReader(plain))}, io.ErrUnexpectedEOF).Input)
	if err != nil || string(got) != plain {
		t.Fatalf("guarded plain text = %q, %v", got, err)
	}
}

// Only what the program states becomes a secret: not a reference in text that
// it reads, and not a mark that another text imitates.
func TestOnlyStatedReferencesBecomeMarks(t *testing.T) {
	marks := NewSecretMarks()
	stated, found := secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd"), secretmatch.ReferenceToken("11234567-89ab-4cde-8f01-23456789abcd")
	mark := marks.Mark(stated)
	forged := strings.Replace(mark, secretMarkPrefix+mark[len(secretMarkPrefix):len(secretMarkPrefix)+8], secretMarkPrefix+"00000000", 1)
	request := OperationRequest{Marks: marks, Argv: Fields{{Value: "x"}, {Value: mark}, {Value: found}, {Value: forged}}, Environment: []string{"A=" + mark}}.Public()
	if got := request.Argv.Values(); got[1] != stated || got[2] != found || got[3] != forged || request.Environment[0] != "A="+stated {
		t.Fatalf("public words = %q %q", got, request.Environment)
	}
	kept := request.WithMarks()
	if kept.Argv[1].Value != mark || kept.Argv[2].Value != found || len(request.StatedSecrets) != 1 {
		t.Fatalf("marked words = %q, stated %q", kept.Argv.Values(), request.StatedSecrets)
	}
	if ids := marks.SecretIDs(forged + found); len(ids) != 0 {
		t.Fatalf("imitations name %q", ids)
	}
}

// Equal and not equal are answered with the value, once it is approved; a
// pattern around it is refused before anybody is asked.
func TestASecretComparesWhole(t *testing.T) {
	const value = "s3cret*"
	for _, tc := range []struct {
		program string
		want    string
		asked   int
	}{
		{`[ "$TOKEN" = 's3cret*' ] && echo same`, "same\n", 1},
		{`test "$TOKEN" != other && echo other`, "other\n", 1},
		{`[[ $TOKEN == 's3cret*' ]] && echo same`, "same\n", 1},
		{`[[ s3cretX == $TOKEN ]] && echo pattern`, "pattern\n", 1},
		{`[[ s3cretX == "$TOKEN" ]] || echo whole`, "whole\n", 1},
		{`[ "a$TOKEN" = 'as3cret*' ] && echo joined`, "joined\n", 1},
		{`case $TOKEN in a | 's3cret*') echo second ;; esac`, "second\n", 2},
		{`case $TOKEN in a) ;; *) echo rest ;; esac`, "rest\n", 1},
		{`case $TOKEN in a) ;; s*) ;; esac`, "", 0},
		{`[[ $TOKEN == s* ]]`, "", 0},
		{`[ -n "$TOKEN" ] && echo set`, "set\n", 0},
	} {
		t.Run(tc.program, func(t *testing.T) {
			f := newEvalFixture(t)
			reference := secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd")
			f.ports.SecretMarks = NewSecretMarks()
			f.ports.SecretBindings = map[string]string{"TOKEN": reference}
			asked := 0
			f.ports.SecretComparison = func(_ context.Context, texts []string, match func([]string) (bool, error)) (bool, error) {
				asked++
				for i := range texts {
					texts[i] = strings.ReplaceAll(texts[i], reference, value)
				}
				return match(texts)
			}
			var out bytes.Buffer
			f.ports.Streams.Output = &out
			_, err := f.run(t, t.Context(), tc.program)
			if out.String() != tc.want || asked != tc.asked {
				t.Fatalf("printed %q after %d questions (%v), want %q after %d", out.String(), asked, err, tc.want, tc.asked)
			}
		})
	}
}

// A mark never answers for the value, in any form that would tell a part of it.
func TestAMarkNeverAnswersForTheValue(t *testing.T) {
	for _, program := range []string{
		`echo ${#TOKEN}`, `echo ${TOKEN:0:4}`, `echo ${TOKEN#s}`, `echo ${TOKEN%s}`, `echo ${TOKEN/s/x}`, `echo ${TOKEN^^}`, `X=abc; echo ${X#$TOKEN}`, `X=abc; echo ${X/"$TOKEN"/x}`,
		`[[ $TOKEN =~ ^s ]]`, `[ "$TOKEN" -gt 1 ]`, `[ 1 -eq "$TOKEN" ]`, `[ -f "$TOKEN" ]`, `case $TOKEN in s*) ;; esac`,
		`echo $((TOKEN))`, `IFS=:; echo $TOKEN`, `read -r a b <<< "$TOKEN"`, `read a <<< "$TOKEN"`, `read -r -d x a <<< "$TOKEN"`,
	} {
		t.Run(program, func(t *testing.T) {
			f := newEvalFixture(t)
			f.ports.SecretMarks = NewSecretMarks()
			f.ports.SecretBindings = map[string]string{"TOKEN": secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd")}
			opaque := false
			f.ports.Refusals = func(_ context.Context, _ io.Writer, report RefusalReport) {
				opaque = opaque || report.Code == policycode.SecretValueOpaque
			}
			_, err := f.run(t, t.Context(), program)
			var refusal *ExpansionError
			if !opaque && (!errors.As(err, &refusal) || refusal.Code != policycode.SecretValueOpaque) {
				t.Fatalf("err = %v, want %v", err, policycode.SecretValueOpaque)
			}
		})
	}
}

// A program that reads a secret through a file gets its value, and never an
// early end when the value is refused.
func TestAProgramsFileHoldsTheValueOrStopsIt(t *testing.T) {
	marks := NewSecretMarks()
	marked := marks.Mark("k=" + secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd") + "\n")
	open := func(deliver func(string) (string, error), stop func(error)) io.ReadCloser {
		file := NewProcessSubstitution("/dev/fd/3", "<(", func() (io.ReadCloser, bool) { return io.NopCloser(strings.NewReader(marked)), true }, nil)
		marks.DeliverFiles(Fields{NewFieldWithParts(file.Path(), Field{}.Span, []FieldPart{{Value: file.Path(), Substitution: file}})}, deliver, stop)
		reader, _ := file.OpenReader()
		return reader
	}
	given, err := io.ReadAll(open(func(text string) (string, error) {
		return secretmatch.ReplaceReferenceTokens(text, func(string) string { return "value" }), nil
	}, nil))
	if err != nil || string(given) != "k=value\n" {
		t.Fatalf("the program read %q, %v", given, err)
	}
	stopped, ended := make(chan error, 1), make(chan error, 1)
	refused := open(func(string) (string, error) { return "", io.ErrNoProgress }, func(err error) { stopped <- err })
	go func() {
		_, err := refused.Read(make([]byte, 64))
		ended <- err
	}()
	if err := <-stopped; err != io.ErrNoProgress {
		t.Fatalf("the program was stopped with %v", err)
	}
	select {
	case err := <-ended:
		t.Fatalf("the program's file ended first: %v", err)
	default:
	}
	_ = refused.Close()
	if err := <-ended; err != io.ErrNoProgress {
		t.Fatalf("the closed file ended with %v", err)
	}
}

// Joined, the lines of a key would be a text that no screen knows; the breaks
// of an encoding say nothing of the secret.
func TestDeletingBreaksKeepsASecretRecognizable(t *testing.T) {
	refusal := io.ErrNoProgress
	for name, tc := range map[string]struct {
		value   string
		encoded bool
		want    string
	}{
		"one line":    {value: "value", want: "a=value;"},
		"its end":     {value: "value\r\n", want: "a=value;"},
		"a key":       {value: "first\nsecond\n"},
		"an encoding": {value: "Zmlyc3Q\nc2Vjb25k", encoded: true, want: "a=Zmlyc3Qc2Vjb25k;"},
	} {
		t.Run(name, func(t *testing.T) {
			marks := NewSecretMarks()
			mark := marks.Mark(secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd"))
			if tc.encoded {
				mark = marks.Encode(mark, func(string) (string, error) { return tc.value, nil })
			}
			text := marks.Public(marks.DeleteBreaks("a=\n"+mark+";\r\n", "\r\n", refusal))
			var failed error
			got := secretmatch.ReplaceReferenceTokens(text, func(id string) string {
				derived, ok := marks.Derived(id)
				if !ok {
					t.Fatalf("no derived text for %q", text)
				}
				made, err := derived.Make(tc.value)
				failed = err
				return made
			})
			if tc.want == "" && failed != refusal || tc.want != "" && (failed != nil || got != tc.want) {
				t.Fatalf("joined %q, %v; want %q", got, failed, tc.want)
			}
		})
	}
}

// A reader can be set up before the program first uses a secret, as in
// sort <(echo "$TOKEN"), so a guard judges what arrives.
func TestAGuardHoldsForASecretThatComesLater(t *testing.T) {
	marks := NewSecretMarks()
	source, sink := io.Pipe()
	file := NewProcessSubstitution("/dev/fd/3", "<(", func() (io.ReadCloser, bool) { return source, true }, nil)
	marks.GuardFiles(Fields{NewFieldWithParts(file.Path(), Field{}.Span, []FieldPart{{Value: file.Path(), Substitution: file}})}, io.ErrNoProgress)
	input := marks.GuardInput(Streams{Input: strings.NewReader("")}, io.ErrNoProgress).Input
	if _, guarded := input.(guardedInput); !guarded {
		t.Fatal("the input has no guard")
	}
	reader, _ := file.OpenReader()
	go func() {
		_, _ = io.WriteString(sink, marks.Mark(secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd")))
		_ = sink.Close()
	}()
	if read, err := io.ReadAll(reader); err != io.ErrNoProgress {
		t.Fatalf("the command read %d bytes, %v", len(read), err)
	}
}
