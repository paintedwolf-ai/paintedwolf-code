package commandprogram

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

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

// A mark never answers for the value, in any form that would tell a part of it.
func TestAMarkNeverAnswersForTheValue(t *testing.T) {
	for _, program := range []string{
		`echo ${#TOKEN}`, `echo ${TOKEN:0:4}`, `echo ${TOKEN#s}`, `echo ${TOKEN%s}`, `echo ${TOKEN/s/x}`, `echo ${TOKEN^^}`,
		`[[ $TOKEN < m ]]`, `[[ $TOKEN =~ ^s ]]`, `[ "$TOKEN" -gt 1 ]`, `[ -f "$TOKEN" ]`, `case $TOKEN in s*) ;; esac`,
		`echo $((TOKEN))`, `IFS=:; echo $TOKEN`, `read -r a b <<< "$TOKEN"`, `read a <<< "$TOKEN"`, `read -r -d x a <<< "$TOKEN"`,
	} {
		t.Run(program, func(t *testing.T) {
			f := newEvalFixture(t)
			f.ports.SecretMarks = NewSecretMarks()
			f.ports.SecretBindings = map[string]string{"TOKEN": secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd")}
			_, err := f.run(t, t.Context(), program)
			var refusal *ExpansionError
			if !errors.As(err, &refusal) || refusal.OpaqueOperation == "" {
				t.Fatalf("err = %v, want an opaque operation", err)
			}
		})
	}
}

