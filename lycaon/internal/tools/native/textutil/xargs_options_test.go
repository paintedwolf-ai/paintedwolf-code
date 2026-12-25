//go:build darwin || linux

package textutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gnuref"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// xargsValues are the values each kind of catalogued option is tried with.
var xargsValues = map[string][]string{
	"count":       {"1", "2", "24"},
	"placeholder": {"{}"},
	"separator":   {",", `\n`},
	"text":        {"STOP", ""},
}

// xargsBatching names what makes a batch under each option that decides it.
var xargsBatching = map[string]string{"-n": "items", "-L": "lines", "-l": "lines", "-I": "replaced", "-i": "replaced"}

// xargsOption is one catalogued xargs option as it is written.
type xargsOption struct {
	key   string
	words []string
}

func (o xargsOption) batching() string { return xargsBatching[o.key] }

// one reports one item per batch, which is also what replacing does.
func (o xargsOption) one() bool { return o.batching() == "items" && o.words[1] == "1" }

// xargsOptions spells every option the catalogue declares for xargs, with each
// value of its kind. An option of an unknown kind fails until it has values.
func xargsOptions(t *testing.T) []xargsOption {
	t.Helper()
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "catalog", err)
	at := slices.IndexFunc(catalog.Commands, func(c toolcontract.CommandSpecification) bool { return c.Name == "xargs" })
	if at < 0 {
		t.Fatal("the catalogue has no xargs")
	}
	var out []xargsOption
	for _, form := range catalog.Commands[at].Forms {
		key := form.Spellings[0]
		if form.Arity <= 0 {
			out = append(out, xargsOption{key, []string{key}})
		}
		if form.Arity == 0 {
			continue
		}
		values := xargsValues[form.ValueRole]
		if len(values) == 0 {
			t.Fatalf("xargs %s takes a %s, which has no values here", key, form.ValueRole)
		}
		for _, value := range values {
			switch {
			case form.Arity > 0:
				out = append(out, xargsOption{key, []string{key, value}})
			case value != "":
				out = append(out, xargsOption{key, []string{key + value}})
			}
		}
	}
	return out
}

// xargsInputs hold every byte that is syntax to xargs, alone and combined:
// quotes, escapes, blanks, empty items and lines, the end marker as a word, a
// line and part of a line, and input that ends inside an item.
var xargsInputs = []string{
	"",
	"one 'two  three'\\ x\n  four\\\\ five \n\nSTOP\nsix\n",
	"a\n''\n \"\" b, \\\nc\nSTOP x\nd STOP e\n",
	"\va\t\n\f\n\r\n'STOP y'\n'ST'OP\nz",
	"a b\nc 'd\ne\n",
	"a\nb ''",
	"a\n\\",
}

// printfChild runs xargs batches as printf '<%s>' would.
type printfChild struct{}

func (printfChild) RunNested(_ context.Context, _ commandprogram.OperationRequest, argv commandprogram.Fields, _ map[string]string, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	var out strings.Builder
	for _, word := range argv.Values()[2:] {
		out.WriteString("<" + word + ">")
	}
	_, err := io.WriteString(streams.Output, out.String())
	return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectAttempted}, err
}

// gnuXargs runs GNU xargs and gives its output, its standard error and whether
// it succeeded.
func gnuXargs(t *testing.T) func(t *testing.T, words []string, stdin string) (string, string, bool) {
	t.Helper()
	reference, ok := gnuref.GNUReference(t.Context(), "xargs", gnuref.GNUFindutils, "v0")
	if !ok {
		t.Fatal("the comparison requires xargs from GNU findutils on PATH")
	}
	return func(t *testing.T, words []string, stdin string) (string, string, bool) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), reference, words...)
		cmd.Args[0] = "xargs"
		cmd.Env = []string{"LC_ALL=C.UTF-8", "PATH=" + filepath.Dir(reference) + ":/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader(stdin)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatalf("GNU xargs %q: %v", words, err)
		}
		// A build may be installed, and name itself, under a prefixed name.
		said := strings.ReplaceAll(stderr.String(), filepath.Base(reference)+": ", "xargs: ")
		return stdout.String(), said, err == nil
	}
}

func quotedWords(words []string) string {
	out := make([]string, len(words))
	for i, word := range words {
		out[i] = "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
	}
	return strings.Join(out, " ")
}

// Any two options the catalogue declares for xargs, in either order, give the
// output, trace and success of GNU xargs for each of xargsInputs. Options that
// ask for different batches are refused, where GNU drops one of them.
func TestXargsOptionPairsAgainstGNU(t *testing.T) {
	t.Parallel()
	gnu := gnuXargs(t)
	options := slices.DeleteFunc(xargsOptions(t), func(o xargsOption) bool { return o.key == "-J" }) // BSD only
	command := []string{"printf", "<%s>", "[{}]"}
	for _, first := range options {
		t.Run(strings.Join(first.words, "_"), func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			h.nested = printfChild{}
			for _, second := range options {
				pair := []xargsOption{first, second}
				source := "xargs " + quotedWords(slices.Concat(first.words, second.words, command))
				if refusedTogether(first, second) {
					h.run(source, "a\n").expectRefusal(t, source, "COMMAND_OPERAND_INVALID")
					continue
				}
				words := append(gnuWords(first, second), command...)
				for _, input := range xargsInputs {
					stdin := delimited(pair, input)
					stdout, stderr, succeeded := gnu(t, words, stdin)
					r := h.run(source, stdin)
					if !succeeded {
						// Both stop at the same fault; how much of the batch it
						// interrupts still ran is not part of the contract.
						if r.err == nil || !strings.HasPrefix(stdout, r.stdout) && !strings.HasPrefix(r.stdout, stdout) {
							t.Errorf("%s with %q: stdout=%q err=%v; GNU fails with %q after %q", source, stdin, r.stdout, r.err, stderr, stdout)
						}
						continue
					}
					if r.err != nil || r.stdout != stdout || r.stderr != stderr || r.result.Status != 0 {
						t.Errorf("%s with %q: stdout=%q stderr=%q result=%+v err=%v; GNU stdout=%q stderr=%q", source, stdin, r.stdout, r.stderr, r.result, r.err, stdout, stderr)
					}
				}
			}
		})
	}
}

// Three inputs get another answer than GNU's on purpose: the end marker counts
// on a last line that no newline ends, an escaped blank is part of its item and
// does not continue the line, and a quote that opens at the end is refused.
func TestXargsAnswersThatDifferFromGNU(t *testing.T) {
	gnu := gnuXargs(t)
	for _, c := range []struct {
		option              []string
		stdin, theirs, ours string
		refused             bool
	}{
		{[]string{"-E", "STOP"}, "a STOP", "<-><a><STOP>", "<-><a>", false},
		{[]string{"-L", "1"}, "a\\ \nb\n", "<-><a ><b>", "<-><a ><-><b>", false},
		{nil, "'", "<->", "", true},
		{nil, "a\n'", "<-><a>", "", true},
	} {
		words := slices.Concat(c.option, []string{"printf", "<%s>", "-"})
		if stdout, stderr, ok := gnu(t, words, c.stdin); !ok || stdout != c.theirs {
			t.Errorf("GNU xargs %q with %q: %q, %q", words, c.stdin, stdout, stderr)
		}
		h := newHarness(t)
		h.nested = printfChild{}
		if r := h.run("xargs "+quotedWords(words), c.stdin); (r.err != nil) != c.refused || r.stdout != c.ours {
			t.Errorf("xargs %q with %q: %q, %v", words, c.stdin, r.stdout, r.err)
		}
	}
}

// refusedTogether reports options that ask for different batches.
func refusedTogether(a, b xargsOption) bool {
	switch {
	case a.batching() == "" || b.batching() == "" || a.batching() == b.batching():
		return false
	case a.batching() == "replaced" && b.one() || b.batching() == "replaced" && a.one():
		return false
	}
	return true
}

// gnuWords is the reference's spelling of a pair. Parallel batches are
// delivered in input order here, which GNU does one at a time, and a child
// reads no terminal here whether or not one is asked for. GNU accepts one item
// per batch without a warning only after the placeholder.
func gnuWords(first, second xargsOption) []string {
	if first.one() && second.batching() == "replaced" {
		first, second = second, first
	}
	var out []string
	for _, option := range []xargsOption{first, second} {
		if option.key != "-P" && option.key != "-o" {
			out = append(out, option.words...)
		}
	}
	return out
}

// delimited gives an input the delimiter that wins, the one declared last.
func delimited(options []xargsOption, input string) string {
	for _, option := range slices.Backward(options) {
		switch {
		case option.key == "-0":
			return strings.ReplaceAll(input, "\n", "\x00")
		case option.key == "-d" && option.words[1] == ",":
			return strings.ReplaceAll(input, "\n", ",")
		case option.key == "-d":
			return input
		}
	}
	return input
}

// BSD -J puts the items of a batch in place of an argument: with every other
// option it makes the batches that the same option makes at the end.
func TestXargsJoinOnlyMovesTheItems(t *testing.T) {
	h := newHarness(t)
	batches := func(source, stdin string) ([][]string, error) {
		log := &batchLog{}
		h.nested = log
		r := h.run(source, stdin)
		return log.batches, r.err
	}
	ordered := func(batches [][]string) [][]string {
		slices.SortFunc(batches, slices.Compare[[]string])
		return batches
	}
	for _, option := range xargsOptions(t) {
		if option.key == "-J" {
			continue
		}
		options := quotedWords(option.words)
		source := "xargs -J % " + options + " printf x % z"
		if option.batching() == "replaced" {
			h.run(source, "a\n").expectRefusal(t, source, "COMMAND_OPERAND_INVALID")
			continue
		}
		for _, input := range xargsInputs {
			stdin := delimited([]xargsOption{option}, input)
			got, failure := batches(source, stdin)
			want, plainFailure := batches("xargs "+options+" printf x z", stdin)
			for i, batch := range want {
				want[i] = slices.Concat(batch[:2], batch[3:], batch[2:3])
			}
			if (failure == nil) != (plainFailure == nil) || !reflect.DeepEqual(ordered(got), ordered(want)) {
				t.Errorf("%s with %q: %q (%v), want %q (%v)", source, stdin, got, failure, want, plainFailure)
			}
		}
	}
}
