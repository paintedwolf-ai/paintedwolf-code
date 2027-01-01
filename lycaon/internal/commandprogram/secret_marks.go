package commandprogram

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A mark stands for a managed secret while one program runs. Its id is random,
// so a reference that the program merely reads in a file never becomes one. It
// is as long as the reference, so replacing one by the other moves no offset.
const secretMarkPrefix = "{{paintedwolf-marked:"

const secretMarkLength = len(secretMarkPrefix) + 36 + len("}}")

var secretMarkPattern = regexp.MustCompile(`\{\{paintedwolf-marked:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\}\}`)

// HoldsSecretMark reports text in which a mark stands for a secret's value.
func HoldsSecretMark(text string) bool {
	return strings.Contains(text, secretMarkPrefix) && secretMarkPattern.MatchString(text)
}

// CountSecretMarks counts the marks in text.
func CountSecretMarks(text string) int { return len(secretMarkPattern.FindAllStringIndex(text, -1)) }

// SecretMarks are one program's marks. The evaluator computes with marks; the
// owners of files, processes and output take them back at the program's edge.
// A nil *SecretMarks marks nothing.
type SecretMarks struct {
	comparison SecretComparison
	// encoded are the marks of encodings that break lines themselves.
	encoded    map[string]bool
	used       atomic.Bool
	mu         sync.RWMutex
	marks      map[string]string
	references map[string]string
	derived    map[string]secretmatch.DerivedText
}

// NewSecretMarks starts a program without marks.
func NewSecretMarks() *SecretMarks {
	return &SecretMarks{marks: map[string]string{}, references: map[string]string{}}
}

// Used reports whether the program has any mark.
func (m *SecretMarks) Used() bool { return m != nil && m.used.Load() }

// Mark replaces each reference in text that the program states itself.
func (m *SecretMarks) Mark(text string) string {
	return m.markWhere(text, func(string) bool { return true })
}

func (m *SecretMarks) markWhere(text string, stated func(id string) bool) string {
	if m == nil || !secretmatch.ContainsReferenceToken(text) {
		return text
	}
	return secretmatch.ReplaceReferenceTokens(text, func(id string) string {
		reference := secretmatch.ReferenceToken(id)
		if !stated(id) {
			return reference
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		mark, ok := m.marks[reference]
		if !ok {
			mark = secretMarkPrefix + uuid.NewString() + "}}"
			m.marks[reference], m.references[mark] = mark, reference
			m.used.Store(true)
		}
		return mark
	})
}

func (m *SecretMarks) bindings(references map[string]string) map[string]string {
	if m == nil || len(references) == 0 {
		return references
	}
	marked := make(map[string]string, len(references))
	for name, reference := range references {
		marked[name] = m.Mark(reference)
	}
	return marked
}

// Public replaces each mark in text by the reference it stands for.
func (m *SecretMarks) Public(text string) string {
	if !m.Used() || !HoldsSecretMark(text) {
		return text
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return secretMarkPattern.ReplaceAllStringFunc(text, func(mark string) string {
		if reference, ok := m.references[mark]; ok {
			return reference
		}
		return mark
	})
}

// Holds reports whether a mark of this program is in text.
func (m *SecretMarks) Holds(text string) bool { return m.Used() && m.Public(text) != text }

// Stored replaces each mark in text by a reference that outlasts the program.
// It reports false when a mark stands for a text made from a secret.
func (m *SecretMarks) Stored(text string) (string, bool) {
	public := m.Public(text)
	for _, id := range m.SecretIDs(text) {
		if _, derived := m.Derived(id); derived {
			return public, false
		}
	}
	return public, true
}

// SecretIDs lists the secrets that the marks in text stand for.
func (m *SecretMarks) SecretIDs(text string) []string {
	if !m.Used() || !HoldsSecretMark(text) {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var ids []string
	for _, mark := range secretMarkPattern.FindAllString(text, -1) {
		if id, ok := secretmatch.ParseReferenceToken(m.references[mark]); ok && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// Held reports whether a mark is in what r still holds.
func (m *SecretMarks) Held(r io.Reader) (bool, error) {
	if !m.Used() {
		return false, nil
	}
	var tail []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		data := slices.Concat(tail, buf[:n])
		if secretMarkPattern.Match(data) {
			return true, nil
		}
		tail = slices.Clone(data[len(data)-partialMark(data):])
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// partialMark is the length of an unfinished mark at the end of data.
func partialMark(data []byte) int {
	from := max(0, len(data)-secretMarkLength+1)
	for i := bytes.IndexByte(data[from:], '{'); i >= 0; {
		start := from + i
		if beginsMark(data[start:]) {
			return len(data) - start
		}
		from = start + 1
		i = bytes.IndexByte(data[from:], '{')
	}
	return 0
}

func beginsMark(text []byte) bool {
	for i, c := range text {
		switch at := i - len(secretMarkPrefix); {
		case at < 0:
			if c != secretMarkPrefix[i] {
				return false
			}
		case at < 36:
			if c != '-' && (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		case c != '}':
			return false
		}
	}
	return true
}

// PublicText turns a stream of text with marks into the text a person or model
// may read. It keeps back an unfinished mark between two parts.
type PublicText struct {
	Marks *SecretMarks
	tail  []byte
}

// Next is the readable text of the next part.
func (p *PublicText) Next(part []byte) []byte {
	if !p.Marks.Used() {
		return part
	}
	data := slices.Concat(p.tail, part)
	keep := partialMark(data)
	p.tail = slices.Clone(data[len(data)-keep:])
	return []byte(p.Marks.Shown(string(data[:len(data)-keep])))
}

// Rest is the text kept back so far.
func (p *PublicText) Rest() []byte { return p.tail }

// PublicWriter writes what it receives to w as readable text. Close writes the
// text kept back and leaves w open.
func (m *SecretMarks) PublicWriter(w io.Writer) io.WriteCloser {
	return &publicWriter{w: w, text: PublicText{Marks: m}}
}

type publicWriter struct {
	mu   sync.Mutex
	w    io.Writer
	text PublicText
}

func (p *publicWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if out := p.text.Next(b); len(out) > 0 {
		if _, err := p.w.Write(out); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

func (p *publicWriter) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	rest := p.text.Rest()
	p.text.tail = nil
	if len(rest) == 0 {
		return nil
	}
	_, err := p.w.Write(rest)
	return err
}

// GuardInput stops a command that computes on its input at the first mark in
// it, before any byte of the mark is read. A program without marks keeps its
// streams as they are.
func (m *SecretMarks) GuardInput(streams Streams, refusal error) Streams {
	return m.guardInput(streams, &markGuard{marks: m, refusal: refusal})
}

// DeliverInput gives a started program its input with what deliver puts in the
// places of marks. A mark without a value stops the program through stop.
func (m *SecretMarks) DeliverInput(streams Streams, deliver func(text string) (string, error), stop func(error)) Streams {
	return m.guardInput(streams, m.delivery(deliver, stop))
}

func (m *SecretMarks) guardInput(streams Streams, guard *markGuard) Streams {
	// A secret can come into use after the reader is set up, so the guard looks
	// at each piece it reads.
	if m == nil || streams.Input == nil || IsNullInput(streams.Input) {
		return streams
	}
	switch input := streams.Input.(type) {
	case activitySharedInput:
		input.guard = guard
		streams.SetReader(0, input)
	case *sharedInput:
		streams.SetReader(0, activitySharedInput{shared: input, guard: guard})
	default:
		streams.SetReader(0, guardedInput{Reader: input, guard: guard})
	}
	return streams
}

type guardedInput struct {
	io.Reader
	guard *markGuard
}

func (g guardedInput) Read(p []byte) (int, error) {
	return g.guard.read(p, g.Reader.Read)
}

func (g guardedInput) ReadContext(ctx context.Context, p []byte) (int, error) {
	return g.guard.read(p, func(b []byte) (int, error) { return readContext(ctx, g.Reader, b) })
}

func (g guardedInput) InputReady() bool { return inputReady(g.Reader) }

func (g guardedInput) SettledSourceMappings(ctx context.Context) ([]toolcontract.StreamSourceMapping, error) {
	if mapped, ok := g.Reader.(MappedInput); ok {
		return mapped.SettledSourceMappings(ctx)
	}
	return nil, nil
}

func (g guardedInput) PipeIdentity() any {
	if pipe, ok := g.Reader.(interface{ PipeIdentity() any }); ok {
		return pipe.PipeIdentity()
	}
	return nil
}

func (g guardedInput) Origins() (bool, []string) {
	if from, ok := g.Reader.(interface{ Origins() (bool, []string) }); ok {
		return from.Origins()
	}
	return false, nil
}

// NegotiateTypedConsumer hands over records of a producer that takes no secrets.
func (g guardedInput) NegotiateTypedConsumer(ctx context.Context, spec TypedPipeConsumerSpec) (*TypedPipeReceiver, bool) {
	if typed, ok := g.Reader.(TypedPipeConsumer); ok {
		return typed.NegotiateTypedConsumer(ctx, spec)
	}
	return nil, false
}

type guardedFile struct {
	guardedInput
	io.Closer
	closed chan struct{}
	once   *sync.Once
}

func newGuardedFile(file io.ReadCloser, guard *markGuard) guardedFile {
	return guardedFile{guardedInput{Reader: file, guard: guard}, file, make(chan struct{}), &sync.Once{}}
}

func (f guardedFile) Read(p []byte) (int, error) {
	n, err := f.guardedInput.Read(p)
	if err != nil && f.guard.stopped() {
		// The program is ending; an end of its file would look complete.
		<-f.closed
	}
	return n, err
}

func (f guardedFile) Close() error {
	f.once.Do(func() { close(f.closed) })
	return f.Closer.Close()
}

// GuardFiles does for the process substitutions among fields what GuardInput
// does for standard input.
func (m *SecretMarks) GuardFiles(fields Fields, refusal error) {
	m.guardFiles(fields, func() *markGuard { return &markGuard{marks: m, refusal: refusal} })
}

// DeliverFiles does for the process substitutions among fields what
// DeliverInput does for standard input.
func (m *SecretMarks) DeliverFiles(fields Fields, deliver func(text string) (string, error), stop func(error)) {
	m.guardFiles(fields, func() *markGuard { return m.delivery(deliver, stop) })
}

func (m *SecretMarks) delivery(deliver func(text string) (string, error), stop func(error)) *markGuard {
	return &markGuard{marks: m, deliver: func(text string) (string, error) { return deliver(m.Public(text)) }, stop: stop}
}

func (m *SecretMarks) guardFiles(fields Fields, guard func() *markGuard) {
	if m == nil {
		return
	}
	for _, field := range fields {
		for _, part := range field.Parts() {
			if part.Substitution.IsInput() {
				part.Substitution.guard = guard()
			}
		}
	}
}

// markGuard reads ahead over an unfinished mark, so its command never sees a
// part of one.
type markGuard struct {
	marks   *SecretMarks
	refusal error
	// deliver, when set, gives the values instead of the refusal; stop ends a
	// started command before it could take the end of its input for a whole.
	deliver       func(text string) (string, error)
	stop          func(error)
	mu            sync.Mutex
	pending, tail []byte
	err           error
	failed        bool
}

// stopped reports that the started command was ended at a mark.
func (g *markGuard) stopped() bool {
	if g == nil || g.stop == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.failed
}

func (g *markGuard) read(p []byte, next func([]byte) (int, error)) (int, error) {
	if g == nil || len(p) == 0 {
		return next(p)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for {
		if len(g.pending) > 0 {
			n := copy(p, g.pending)
			g.pending = g.pending[n:]
			return n, nil
		}
		if g.err != nil {
			return 0, g.err
		}
		n, err := next(p)
		if len(g.tail) == 0 && !g.marks.Used() {
			return n, err
		}
		if len(g.tail) == 0 && partialMark(p[:n]) == 0 && !secretMarkPattern.Match(p[:n]) {
			return n, err
		}
		data := slices.Concat(g.tail, p[:n])
		if secretMarkPattern.Match(data) {
			if g.deliver == nil {
				g.tail, g.err = nil, g.refusal
				return 0, g.err
			}
			ends := secretMarkPattern.FindAllIndex(data, -1)
			end := ends[len(ends)-1][1]
			text, failed := g.deliver(string(data[:end]))
			if failed != nil {
				g.tail, g.err = nil, failed
				g.failed = true
				g.stop(failed)
				return 0, g.err
			}
			keep := 0
			if err == nil {
				keep = partialMark(data[end:])
			}
			g.pending = append([]byte(text), data[end:len(data)-keep]...)
			g.tail, g.err = slices.Clone(data[len(data)-keep:]), err
			continue
		}
		keep := 0
		if err == nil {
			keep = partialMark(data)
		}
		g.pending, g.tail, g.err = data[:len(data)-keep], slices.Clone(data[len(data)-keep:]), err
	}
}

// MarkedWords are a command's words with marks in the places of secrets.
type MarkedWords struct {
	Argv        Fields
	Environment []string
}

// Public gives the owners of a command its words with references in the places
// of marks; Marked keeps the words as they were. A reference that is left in
// Marked came from text that the program read.
func (r OperationRequest) Public() OperationRequest {
	if r.Marks == nil || r.Marked != nil {
		return r
	}
	stated := func(id string) bool { return slices.Contains(r.StatedSecrets, id) }
	argv, environment, changed := slices.Clone(r.Argv), slices.Clone(r.Environment), false
	ids := slices.Clone(r.StatedSecrets)
	convert := func(text string) (marked, public string) {
		marked = r.Marks.markWhere(text, stated)
		public = r.Marks.Public(marked)
		if changed = changed || marked != public; marked != public {
			for _, id := range r.Marks.SecretIDs(marked) {
				if !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
		}
		return marked, public
	}
	marked := MarkedWords{Argv: slices.Clone(r.Argv), Environment: slices.Clone(r.Environment)}
	for i, field := range r.Argv {
		marked.Argv[i] = field.mapText(func(text string) string { text, _ = convert(text); return text })
		argv[i] = field.mapText(func(text string) string { _, text = convert(text); return text })
	}
	for i, entry := range r.Environment {
		marked.Environment[i], environment[i] = convert(entry)
	}
	if !changed {
		return r
	}
	r.Marked, r.Argv, r.Environment, r.StatedSecrets = &marked, argv, environment, ids
	return r
}

// WithMarks is the request a command that carries text through receives.
func (r OperationRequest) WithMarks() OperationRequest {
	if r.Marked != nil {
		r.Argv, r.Environment = r.Marked.Argv, r.Marked.Environment
	}
	return r
}

// mapText rewrites the literal text of f. rewrite keeps lengths.
func (f Field) mapText(rewrite func(string) string) Field {
	f.Value = rewrite(f.Value)
	if f.slicedFrom != "" {
		f.slicedFrom = rewrite(f.slicedFrom)
	}
	if f.parts != nil {
		parts := slices.Clone(*f.parts)
		for i := range parts {
			if parts[i].Substitution == nil {
				parts[i].Value = rewrite(parts[i].Value)
			}
		}
		f.parts = &parts
	}
	return f
}

type secretTextUse struct{ arguments, input bool }

// secretTextCommands pass the text of their arguments or their input on as it
// is. Every other command would compute on a mark.
var secretTextCommands = map[string]secretTextUse{
	"echo": {arguments: true}, "printf": {arguments: true}, "printenv": {arguments: true}, "export": {arguments: true},
	"cat": {input: true}, "base64": {input: true}, "tee": {input: true}, "tr": {input: true},
	// sqlite3 puts a mark into a row's text and refuses it anywhere else.
	"sqlite3": {arguments: true, input: true},
	"xargs":   {arguments: true, input: true}, "env": {arguments: true, input: true},
	"timeout": {arguments: true, input: true}, "nohup": {arguments: true, input: true},
}

// CarriesSecretArguments reports a command that passes its arguments on, or
// that the evaluator runs itself and which so knows marks.
func CarriesSecretArguments(name string) bool {
	return evaluatorKnows(name) || secretTextCommands[name].arguments
}

// CarriesSecretInput reports a command that passes its input on as it is.
func CarriesSecretInput(name string) bool {
	return evaluatorKnows(name) || secretTextCommands[name].input
}

func evaluatorKnows(name string) bool {
	_, ok := evaluatorBuiltins[name]
	return ok
}
