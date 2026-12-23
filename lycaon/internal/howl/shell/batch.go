package shell

import (
	"bufio"
	"context"
	"io"
	"strings"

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
	onDot              func(line string) error
	onStmt             func(text string, toks []string) error
}

func (s *session) script(ctx context.Context, r io.Reader) error {
	b := batch{src: bufio.NewReaderSize(r, 4096), bol: true, line: s.progress.lines + 1}
	err := b.run(ctx, s)
	if err != nil && b.hasSQL {
		// The statement could not even be read, so it is where the script stopped.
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

func (s *session) scanScript(ctx context.Context, r io.Reader, onDot func(line string) error, onStmt func(text string, toks []string) error) error {
	b := batch{src: bufio.NewReaderSize(r, 4096), bol: true, onDot: onDot, onStmt: onStmt}
	return b.run(ctx, s)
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
func (b *batch) take(ch byte) bool {
	p, err := b.src.Peek(1)
	if err != nil || p[0] != ch {
		return false
	}
	_, _ = b.src.ReadByte()
	return true
}
func (b *batch) run(ctx context.Context, s *session) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ch, err := b.src.ReadByte()
		if err == io.EOF {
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
				if err == io.EOF {
					break
				}
				if err != nil {
					return err
				}
			}
			line := strings.TrimRight(b.text.String(), "\r\n")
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
			if ch == '*' && b.take('/') {
				b.blockComment = false
				if err := b.push('/'); err != nil {
					return err
				}
			}
		case b.lineComment:
			if ch == '\n' {
				b.lineComment = false
			}
		case b.quote != 0:
			if ch == b.quote {
				if ch != ']' && b.take(ch) {
					if err := b.push(ch); err != nil {
						return err
					}
				} else {
					b.quote = 0
				}
			}
		case ch == '/' && b.take('*'):
			b.blockComment = true
			if err := b.push('*'); err != nil {
				return err
			}
		case ch == '-' && b.take('-'):
			b.lineComment = true
			if err := b.push('-'); err != nil {
				return err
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
	b.lexed += len(text)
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
	if b.onStmt != nil {
		return b.onStmt(text, toks)
	}
	if started {
		s.begin(ctx, b.first, text[b.start:])
	}
	return s.statement(ctx, text, toks)
}
