package gitcmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/tools"
)

// credentialOutput passes Git's output on, and holds back what shows a
// credential file until the chat is recorded as having read it.
type credentialOutput struct {
	ctx  context.Context
	tc   tools.ToolContext
	root string
	w    io.Writer

	partial bytes.Buffer
	held    bytes.Buffer

	// named are the credential files the command prints because an operand
	// names them; text is a printed line's own text in such a file.
	named []*shownFile
	text  func(line []byte) []byte
	patch *patchSection
}

// shownFile is a credential file and the part of its content Git printed.
type shownFile struct {
	path    string
	content strings.Builder
}

// patchSection is one file's part of a patch.
type patchSection struct {
	// graph is the width of the log graph drawn before each line, and columns
	// the number of change markers before each content line, 0 before a hunk.
	graph, columns int
	// before and after are set when that side is a credential file.
	before, after *shownFile
}

var (
	patchHeader = regexp.MustCompile(`^[|*\\/_ ]*diff --(?:git|cc|combined) `)
	// blamePrefix is what blame prints before a line's own text.
	blamePrefix = regexp.MustCompile(`^\^?[0-9a-f]+ .*?\d+\) `)
)

// recordCredentialOutput returns the writer that follows this command's
// output into w.
func (p Prepared) recordCredentialOutput(ctx context.Context, tc tools.ToolContext, root, dir string, w io.Writer) *credentialOutput {
	o := &credentialOutput{ctx: ctx, tc: tc, root: root, w: w, text: func(line []byte) []byte { return line }}
	name := func(path string) {
		if file := credentialFile(tc, path); file != nil {
			o.named = append(o.named, file)
		}
	}
	switch p.command.spec.Name {
	case "git blame":
		o.text = blameText
		if has(p.Argv, "--porcelain") {
			o.text = porcelainBlameText
		}
		for _, operand := range p.Argv.Operands() {
			path := operand.Value
			if !filepath.IsAbs(path) {
				path = filepath.Join(dir, path)
			}
			name(path)
		}
	case "git show", "git cat-file":
		if p.command.spec.Name == "git cat-file" && !has(p.Argv, "-p") {
			break
		}
		for _, operand := range p.Argv.Operands() {
			if path, ok := objectPath(operand.Value); ok {
				base := root
				if strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../") {
					base = dir
				}
				name(filepath.Join(base, filepath.FromSlash(path)))
			}
		}
	}
	return o
}

// objectPath is the path in REV:PATH, :PATH or :STAGE:PATH.
func objectPath(object string) (string, bool) {
	rev, path, ok := strings.Cut(object, ":")
	if !ok || path == "" || (rev == "" && path[0] == '/') {
		return "", false
	}
	if rev == "" && len(path) > 2 && path[1] == ':' && path[0] >= '0' && path[0] <= '3' {
		path = path[2:]
	}
	return path, true
}

func blameText(line []byte) []byte { return line[len(blamePrefix.Find(line)):] }

// porcelainBlameText is a tab and the line's text; every other line is a header.
func porcelainBlameText(line []byte) []byte {
	text, ok := bytes.CutPrefix(line, []byte("\t"))
	if !ok {
		return nil
	}
	return text
}

// credentialFile is path when it is a credential file, otherwise nil.
func credentialFile(tc tools.ToolContext, path string) *shownFile {
	if _, ok := tc.CredentialPath(path); !ok {
		return nil
	}
	return &shownFile{path: path}
}

func (o *credentialOutput) Write(p []byte) (int, error) {
	rest := p
	for {
		end := bytes.IndexByte(rest, '\n')
		if end < 0 {
			o.partial.Write(rest)
			return len(p), nil
		}
		line := rest[:end+1]
		if o.partial.Len() > 0 {
			o.partial.Write(line)
			line = bytes.Clone(o.partial.Bytes())
			o.partial.Reset()
		}
		if err := o.line(line); err != nil {
			return 0, err
		}
		rest = rest[end+1:]
	}
}

func (o *credentialOutput) line(line []byte) error {
	for _, file := range o.named {
		file.content.Write(o.text(line))
	}
	if err := o.patchLine(line); err != nil {
		return err
	}
	if len(o.named) > 0 || (o.patch != nil && (o.patch.before != nil || o.patch.after != nil)) {
		o.held.Write(line)
		return nil
	}
	_, err := o.w.Write(line)
	return err
}

// patchLine follows the patch grammar Git writes: a section header, the names
// of both sides, then hunks whose lines each begin with their change markers.
func (o *credentialOutput) patchLine(line []byte) error {
	if s := o.patch; s != nil {
		text := line[min(s.graph, len(line)):]
		switch {
		case bytes.HasPrefix(text, []byte("@@")):
			s.columns = len(text) - len(bytes.TrimLeft(text, "@")) - 1
			return nil
		case s.columns > 0 && (len(text) == 0 || bytes.IndexByte([]byte(" +-\\\n"), text[0]) >= 0):
			s.add(text)
			return nil
		case s.columns == 0 && bytes.HasPrefix(text, []byte("--- ")):
			s.before = o.patchSide(string(text[4:]))
			return nil
		case s.columns == 0 && bytes.HasPrefix(text, []byte("+++ ")):
			s.after = o.patchSide(string(text[4:]))
			return nil
		case s.columns > 0:
			if err := o.endSection(); err != nil {
				return err
			}
		}
	}
	if header := patchHeader.Find(line); header != nil {
		if err := o.endSection(); err != nil {
			return err
		}
		o.patch = &patchSection{graph: bytes.Index(header, []byte("diff --"))}
	}
	return nil
}

func (s *patchSection) add(text []byte) {
	if len(text) <= s.columns {
		return
	}
	markers, content := text[:s.columns], text[s.columns:]
	if s.before != nil && bytes.IndexByte(markers, '+') < 0 {
		s.before.content.Write(content)
	}
	if s.after != nil && bytes.IndexByte(markers, '-') < 0 {
		s.after.content.Write(content)
	}
}

// patchSide is the credential file a side names, written as PREFIX/PATH or,
// when the repository turns prefixes off, PATH. Git quotes special bytes.
func (o *credentialOutput) patchSide(name string) *shownFile {
	name = strings.TrimRight(name, "\t\r\n")
	if unquoted, err := strconv.Unquote(name); err == nil {
		name = unquoted
	}
	if _, path, ok := strings.Cut(name, "/"); ok {
		if file := credentialFile(o.tc, filepath.Join(o.root, filepath.FromSlash(path))); file != nil {
			return file
		}
	}
	return credentialFile(o.tc, filepath.Join(o.root, filepath.FromSlash(name)))
}

// endSection records what the patch section showed and, unless the whole
// output waits for a named file, passes it on.
func (o *credentialOutput) endSection() error {
	if o.patch == nil {
		return nil
	}
	before, after := o.patch.before, o.patch.after
	o.patch = nil
	if before != nil && after != nil && before.path == after.path {
		before.content.WriteString(after.content.String())
		after = nil
	}
	if err := recordShown(o.ctx, o.tc, before, after); err != nil || len(o.named) > 0 {
		return err
	}
	_, err := o.held.WriteTo(o.w)
	return err
}

// recordShown records the chat as having read files; a nil file is none.
func recordShown(ctx context.Context, tc tools.ToolContext, files ...*shownFile) error {
	for _, file := range files {
		if file == nil {
			continue
		}
		if err := tc.ObserveCredentialDelivery(ctx, file.path, "", file.content.String()); err != nil {
			return fmt.Errorf("record credential file read: %w", err)
		}
	}
	return nil
}

// finish records and passes on what is still held when Git ends.
func (o *credentialOutput) finish() error {
	if o.partial.Len() > 0 {
		line := bytes.Clone(o.partial.Bytes())
		o.partial.Reset()
		if err := o.line(line); err != nil {
			return err
		}
	}
	if err := o.endSection(); err != nil {
		return err
	}
	if err := recordShown(o.ctx, o.tc, o.named...); err != nil {
		return err
	}
	_, err := o.held.WriteTo(o.w)
	return err
}
