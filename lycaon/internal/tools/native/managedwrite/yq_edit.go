package managedwrite

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/itchyny/gojq"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
)

// SecretVariable is a program variable whose text holds references.
type SecretVariable struct {
	Name string
	IDs  []string
}

// DocumentEdit is a jq edit of a structured file. The program runs with
// stand-ins: each reference followed by a mark that no file can know. Only
// the finished result takes the values in.
type DocumentEdit struct {
	// Query is the expression as the command states it.
	Query          string
	Variables      []nativejq.Variable
	ExplicitFormat string

	program string
	mark    string
	// written and compared are the references by what the program does with them.
	written, compared []string
}

func newMark() string { return "#" + rand.Text() }

func markReferences(text, mark string) string {
	return secretmatch.ReplaceReferenceTokens(text, func(id string) string { return secretmatch.ReferenceToken(id) + mark })
}

// compose checks query and keeps the program to run for it.
func (e *DocumentEdit) compose(query string, secrets []SecretVariable) error {
	program, c, err := composeProgram(query, e.mark, secrets)
	if err != nil {
		return err
	}
	e.Query, e.program = query, program
	e.written, e.compared = referencesNamed(c.written, secrets), referencesNamed(c.compared, secrets)
	if len(e.written)+len(e.compared) == 0 {
		return outsideSinkReject("yq", "builtin_argument", "expression")
	}
	return nil
}

// referencesNamed turns variables into the references they hold.
func referencesNamed(names []string, secrets []SecretVariable) []string {
	var ids []string
	for _, name := range names {
		found := []string{name}
		for _, v := range secrets {
			if "$"+v.Name == name {
				found = v.IDs
			}
		}
		if !strings.HasPrefix(found[0], "$") {
			ids = append(ids, found...)
		}
	}
	return ids
}

// encodedText is what an encoding of a text with stand-ins stands for.
type encodedText struct{ standIn, format, text string }

// editRun is one run of the program, before or after the values are known.
type editRun struct {
	edit *DocumentEdit
	// resolution is nil before the values are known.
	resolution *secretcap.Resolution
	encoded    []encodedText
	// undecided reports a comparison that only the value settles.
	undecided bool
	matched   []matchedText
	err       error
}

// matchedText is a text that equals one with these secrets.
type matchedText struct {
	text string
	ids  []string
}

var errEncodedStructure = errors.New("only a text with a secret can be encoded")

// edit runs the program over doc and returns the changed text. Without a
// resolution it returns what can be refused before any secret is looked up.
func (e *DocumentEdit) edit(ctx context.Context, doc *nativejq.Document, content string, resolution *secretcap.Resolution) (string, error) {
	run := &editRun{edit: e, resolution: resolution}
	program, err := nativejq.CompileProgram(e.program, nativejq.ProgramOptions{Variables: e.Variables, Functions: []gojq.CompilerOption{
		gojq.WithFunction(encodeFunction, 1, 1, run.encode),
		gojq.WithFunction(sameFunction, 3, 3, run.compare),
	}})
	if err != nil {
		return "", nativejq.RejectQuery(e.Query, errors.New(run.unmarked(err.Error())))
	}
	doc.WithoutQuotes()
	inputs, err := doc.Inputs()
	if err != nil {
		return "", err
	}
	outputs, err := doc.Run(ctx, program, e.Query, inputs)
	if errors.Is(run.err, errEncodedStructure) {
		return "", expressionReject(problemStructure, e.Query, "")
	}
	if err != nil {
		return "", run.unmarkedError(err)
	}
	for i := range outputs {
		if outputs[i].Value, err = run.fillValue(outputs[i].Value); err != nil {
			return "", err
		}
	}
	doc.SpellWith(resolution.QuoteForFile)
	text, err := doc.Apply(e.Query, inputs, outputs)
	if resolution == nil && run.undecided {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return text, run.noteMatched(ctx, doc, content, inputs)
}

// encode stands for the encoding of a text. What holds no secret is encoded
// at once.
func (r *editRun) encode(v any, args []any) any {
	format, _ := args[0].(string)
	if !r.holds(v) {
		out, err := encodeText(format, v)
		if err != nil {
			return err
		}
		return out
	}
	text, isText := v.(string)
	switch {
	case !isText:
		r.err = errEncodedStructure
		return r.err
	case format == "@text":
		return text
	}
	standIn := "<" + format + " " + strconv.Itoa(len(r.encoded)+1) + ">" + r.edit.mark
	r.encoded = append(r.encoded, encodedText{standIn: standIn, format: format, text: text})
	return standIn
}

// encodeText is jq's own encoding.
func encodeText(format string, v any) (string, error) {
	query, err := gojq.Parse(format)
	if err != nil {
		return "", err
	}
	out, _ := query.Run(v).Next()
	if err, failed := out.(error); failed {
		return "", err
	}
	text, ok := out.(string)
	if !ok {
		return "", fmt.Errorf("%s gave no text", format)
	}
	return text, nil
}

// holds reports a stand-in anywhere in v.
func (r *editRun) holds(v any) bool {
	switch v := v.(type) {
	case string:
		return strings.Contains(v, r.edit.mark)
	case []any:
		return slices.ContainsFunc(v, r.holds)
	case *gojq.OrderedObject:
		return slices.ContainsFunc(v.Keys(), func(key string) bool {
			child, _ := v.Get(key)
			return r.holds(child)
		})
	default:
		return false
	}
}

// compare answers whether two values are the same once the secrets are in.
// Before the values are known, a text with a secret may be any text.
func (r *editRun) compare(_ any, args []any) any {
	left, right := args[1], args[2]
	if r.resolution == nil && (r.holds(left) || r.holds(right)) &&
		gojq.TypeOf(left) == gojq.TypeOf(right) && gojq.Compare(left, right) != 0 {
		r.undecided = true
		return true
	}
	filledLeft, err := r.fillValue(left)
	if err != nil {
		return err
	}
	filledRight, err := r.fillValue(right)
	if err != nil {
		return err
	}
	same := gojq.Compare(filledLeft, filledRight) == 0
	if same && r.resolution != nil {
		r.match(left, right)
		r.match(right, left)
	}
	return same == (args[0] == "==")
}

// match keeps a text without secrets that equals one with them.
func (r *editRun) match(plain, secret any) {
	text, isText := plain.(string)
	with, named := secret.(string)
	if isText && named && !r.holds(plain) && r.holds(secret) {
		r.matched = append(r.matched, matchedText{text: text, ids: r.referencesIn(with)})
	}
}

// fillValue puts the values in the place of their stand-ins.
func (r *editRun) fillValue(v any) (any, error) {
	if !r.holds(v) {
		return v, nil
	}
	switch v := v.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			var err error
			if out[i], err = r.fillValue(item); err != nil {
				return nil, err
			}
		}
		return out, nil
	case *gojq.OrderedObject:
		out := gojq.NewObject(v.Len())
		for _, key := range v.Keys() {
			child, _ := v.Get(key)
			filled, err := r.fillValue(child)
			if err != nil {
				return nil, err
			}
			out.Set(key, filled)
		}
		return out, nil
	default:
		return r.fill(v.(string))
	}
}

func (r *editRun) fill(text string) (string, error) {
	for _, e := range slices.Backward(r.encoded) {
		if !strings.Contains(text, e.standIn) {
			continue
		}
		inner, err := r.fill(e.text)
		if err != nil {
			return "", err
		}
		encoded, err := encodeText(e.format, inner)
		if err != nil {
			return "", err
		}
		for _, id := range r.referencesIn(e.text) {
			r.resolution.NoteEncoding(id, encoded)
		}
		text = strings.ReplaceAll(text, e.standIn, encoded)
	}
	text = r.unmarked(text)
	if r.resolution == nil {
		return text, nil
	}
	return r.resolution.Substitute(text)
}

// referencesIn lists the secrets of a text, those inside its encodings too.
func (r *editRun) referencesIn(text string) []string {
	ids := referenceIDs(text)
	for _, e := range r.encoded {
		if strings.Contains(text, e.standIn) {
			ids = append(ids, r.referencesIn(e.text)...)
		}
	}
	return ids
}

func (r *editRun) unmarked(text string) string {
	return strings.ReplaceAll(text, r.edit.mark, "")
}

// unmarkedError shows references where the program had stand-ins.
func (r *editRun) unmarkedError(err error) error {
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) {
		return err
	}
	reject = reject.Clone()
	for key, value := range reject.Data {
		if text, isText := value.(string); isText {
			reject.Data[key] = r.unmarked(text)
		}
	}
	return reject
}

const (
	matchedPlaces = `paths(type == "string" and . == $text)`
	namedPlace    = `setpath($place; $name)`
)

// noteMatched tells the resolution how the file spells a text that a
// comparison found there, so that the change shows its reference.
func (r *editRun) noteMatched(ctx context.Context, doc *nativejq.Document, content string, inputs []any) error {
	doc.SpellWith(nil)
	for _, m := range r.matched {
		find, err := nativejq.CompileProgram(matchedPlaces, nativejq.ProgramOptions{Variables: []nativejq.Variable{{Name: "text", Value: m.text}}})
		if err != nil {
			return err
		}
		places, err := doc.Run(ctx, find, matchedPlaces, inputs)
		if err != nil {
			return err
		}
		for _, place := range places {
			name, err := nativejq.CompileProgram(namedPlace, nativejq.ProgramOptions{Variables: []nativejq.Variable{
				{Name: "place", Value: place.Value}, {Name: "name", Value: secretmatch.ReferenceToken(m.ids[0])},
			}})
			if err != nil {
				return err
			}
			outputs, err := doc.Run(ctx, name, namedPlace, inputs[place.Input:place.Input+1])
			if err != nil {
				return err
			}
			named := make([]nativejq.Output, len(inputs))
			for i, input := range inputs {
				named[i] = nativejq.Output{Value: input, Input: i}
			}
			named[place.Input].Value = outputs[0].Value
			text, err := doc.Apply(namedPlace, inputs, named)
			if err != nil {
				return err
			}
			r.resolution.NoteSpelling(m.ids[0], replacedText(content, text))
		}
	}
	return nil
}
