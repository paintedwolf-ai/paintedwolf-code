package shell

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

// batch only locates candidate statement boundaries. SQLite proves each
// completed statement by tokenizing it and preparing its exact byte span.
type batch struct {
	src                                    *bufio.Reader
	text                                   strings.Builder
	quote                                  byte
	lineComment, blockComment, hasSQL, bol bool
	read, lexed                            int
	// line is the script line being read. The statement in text begins at
	// byte start, on line first.
	line, first, start int
	// column counts the characters of the line that are read, and origin is where
	// text begins.
	column int
	origin Place
	onDot  func(line string) error
	onStmt func(text string, toks []string) error
}

func (s *session) script(ctx context.Context, r io.Reader) error {
	if err := s.store.usable(); err != nil {
		return err
	}
	b := batch{src: bufio.NewReaderSize(r, 4096), bol: true, line: s.progress.lines + 1}
	err := b.run(ctx, s)
	if err != nil && b.hasSQL {
		// This input stopped before statement or dot could count it.
		s.statements++
		s.begin(ctx, b.first, b.text.String()[b.start:])
	}
	// Each command argument starts a line of its own.
	s.progress.lines = b.line
	return err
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
		return reached(hardening.BoundScript, sqlconn.MaxSQL*MaxStatements)
	}
	if b.text.Len() >= sqlconn.MaxSQL {
		return reached(hardening.BoundStatement, sqlconn.MaxSQL)
	}
	if b.text.Len() == 0 {
		b.origin = Place{Line: b.line, Column: b.column + 1}
	}
	b.text.WriteByte(ch)
	if utf8.RuneStart(ch) {
		b.column++
	}
	b.bol = ch == '\n'
	if b.bol {
		b.line++
		b.column = 0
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
func (b *batch) run(ctx context.Context, s *session) error {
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
			b.hasSQL, b.first, b.start = true, b.line, 0
			for {
				if err := b.push(ch); err != nil {
					return err
				}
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
			text := b.text.String()
			if !utf8.ValidString(text) {
				return fail(Syntax, "invalid UTF-8 in script")
			}
			line := strings.TrimRight(text, "\r\n")
			b.text.Reset()
			b.hasSQL = false
			if b.onDot != nil {
				if err := b.onDot(line); err != nil {
					return err
				}
				continue
			}
			s.begin(ctx, b.first, line)
			if err := s.dot(ctx, line); err != nil {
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
			if err := b.flush(ctx, s, true); err != nil {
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
		return b.flush(ctx, s, false)
	}
	return nil
}
func (b *batch) flush(ctx context.Context, s *session, terminated bool) error {
	text := b.text.String()
	if !utf8.ValidString(text) {
		return fail(Syntax, "invalid UTF-8 in script")
	}
	b.lexed += len(text)
	toks, complete, err := sqlconn.Lex(s.store.c, text)
	if err != nil {
		return err
	}
	// A terminator inside a trigger body does not end the statement.
	if terminated && !complete {
		if b.lexed > sqlconn.MaxSQL*MaxStatements {
			return reached(hardening.BoundScript, sqlconn.MaxSQL*MaxStatements)
		}
		return nil
	}
	b.text.Reset()
	started := b.hasSQL
	b.hasSQL = false
	if b.onStmt != nil {
		return b.onStmt(text, toks)
	}
	if started {
		s.begin(ctx, b.first, text[b.start:])
	}
	s.origin = b.origin
	return s.statement(ctx, text, toks)
}
