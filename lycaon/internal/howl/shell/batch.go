package shell

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

// batch only locates candidate statement boundaries. SQLite proves each
// completed statement by tokenizing it and preparing its exact byte span.
type batch struct {
	src                                    *bufio.Reader
	text                                   strings.Builder
	quote                                  byte
	lineComment, blockComment, hasSQL, bol bool
	read                                   int
	// line is the script line being read. The statement in text begins at
	// byte start, on line first.
	line, first, start int
}

func (s *session) script(ctx context.Context, r io.Reader) error {
	b := batch{src: bufio.NewReaderSize(r, 4096), bol: true, line: s.progress.lines + 1}
	err := b.run(ctx, s, func(first int, line string) error {
		s.begin(ctx, first, line)
		return s.dot(ctx, line)
	}, func(first int, started bool, text string, start int, toks []string) error {
		if started {
			s.begin(ctx, first, text[start:])
		}
		return s.statement(ctx, text, toks)
	})
	if err != nil && b.hasSQL {
		// This input stopped before statement or dot could count it.
		s.statements++
		s.begin(ctx, b.first, b.text.String()[b.start:])
	}
	// Each command argument starts a line of its own.
	s.progress.lines = b.line
	return err
}

func (s *session) scanScript(ctx context.Context, r io.Reader, onDot func(line string) error, onStmt func(text string, toks []string) error) error {
	b := batch{src: bufio.NewReaderSize(r, 4096), bol: true}
	return b.run(ctx, s, func(_ int, line string) error {
		return onDot(line)
	}, func(_ int, _ bool, text string, _ int, toks []string) error {
		return onStmt(text, toks)
	})
}

// sql marks the first token of a statement, after any leading comment.
func (b *batch) sql() {
	if !b.hasSQL {
		b.hasSQL, b.first, b.start = true, b.line, b.text.Len()-1
	}
}

func (b *batch) push(ch byte) error {
	b.read++
	if b.read > sqlconn.MaxSQL*MaxStatements {
		return fail(BudgetExceeded, "script exceeds input limit")
	}
	if b.text.Len() >= sqlconn.MaxSQL {
		return fail(BudgetExceeded, "statement exceeds SQL limit")
	}
	b.text.WriteByte(ch)
	b.bol = ch == '\n'
	if b.bol {
		b.line++
	}
	return nil
}

// take adds the next byte to the statement if it is ch. The end of the input
// is no match; any other read error ends the script, because Peek has already
// consumed it.
func (b *batch) take(ch byte) (bool, error) {
	p, err := b.src.Peek(1)
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil || p[0] != ch {
		return false, err
	}
	if _, err := b.src.ReadByte(); err != nil {
		return false, err
	}
	return true, b.push(ch)
}

// A review and its command must describe the same text. JSON replaces
// malformed bytes, so reject them before interpreting SQL or dot commands.
func (b *batch) scriptText() (string, error) {
	text := b.text.String()
	if !utf8.ValidString(text) {
		return "", fail(Syntax, "invalid UTF-8 in script")
	}
	return text, nil
}

func (b *batch) run(ctx context.Context, s *session, onDot func(first int, line string) error, onStmt func(first int, started bool, text string, start int, toks []string) error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ch, err := b.src.ReadByte()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if b.bol && ch == '.' && !b.hasSQL && !b.blockComment && !b.lineComment && b.quote == 0 {
			b.text.Reset()
			for {
				if err := b.push(ch); err != nil {
					return err
				}
				b.sql()
				if ch == '\n' {
					break
				}
				ch, err = b.src.ReadByte()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return err
				}
			}
			text, err := b.scriptText()
			if err != nil {
				return err
			}
			line := strings.TrimRight(text, "\r\n")
			b.text.Reset()
			b.hasSQL = false
			if err := onDot(b.first, line); err != nil {
				return err
			}
			continue
		}
		if err := b.push(ch); err != nil {
			return err
		}
		switch {
		case b.blockComment:
			if ch == '*' {
				closed, err := b.take('/')
				if err != nil {
					return err
				}
				b.blockComment = !closed
			}
		case b.lineComment:
			if ch == '\n' {
				b.lineComment = false
			}
		case b.quote != 0:
			if ch != b.quote {
				break
			}
			doubled := false
			if ch != ']' {
				if doubled, err = b.take(ch); err != nil {
					return err
				}
			}
			if !doubled {
				b.quote = 0
			}
		case ch == '/':
			if b.blockComment, err = b.take('*'); err != nil {
				return err
			}
			if !b.blockComment {
				b.sql()
			}
		case ch == '-':
			if b.lineComment, err = b.take('-'); err != nil {
				return err
			}
			if !b.lineComment {
				b.sql()
			}
		case ch == ';':
			if err := b.flush(ctx, s, true, onStmt); err != nil {
				return err
			}
		case ch == '\'' || ch == '"' || ch == '\x60' || ch == '[':
			b.sql()
			b.quote = ch
			if ch == '[' {
				b.quote = ']'
			}
		case ch != ' ' && ch != '\n' && ch != '\r' && ch != '\t' && ch != '\f':
			b.sql()
		}
	}
	if b.hasSQL {
		return b.flush(ctx, s, false, onStmt)
	}
	return nil
}
func (b *batch) flush(ctx context.Context, s *session, terminated bool, onStmt func(first int, started bool, text string, start int, toks []string) error) error {
	text, err := b.scriptText()
	if err != nil {
		return err
	}
	toks, complete, err := sqlconn.Lex(s.store.c, text)
	if err != nil {
		return err
	}
	if terminated && !complete {
		return fail(Unsupported, "unsupported compound statement")
	}
	b.text.Reset()
	started := b.hasSQL
	b.hasSQL = false
	return onStmt(b.first, started, text, b.start, toks)
}
