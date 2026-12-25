package shell

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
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
	onDot                                  func(line string) error
	onStmt                                 func(text string, toks []string) error
}

func (s *session) script(ctx context.Context, r io.Reader) error {
	b := batch{src: bufio.NewReaderSize(r, 4096), bol: true}
	return b.run(ctx, s)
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
			line := strings.TrimRight(b.text.String(), "\r\n")
			if b.onDot != nil {
				if err := b.onDot(line); err != nil {
					return err
				}
			} else if b.onStmt == nil {
				if err := s.dot(ctx, line); err != nil {
					return err
				}
			}
			b.text.Reset()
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
			b.hasSQL = b.hasSQL || !b.blockComment
		case ch == '-':
			if b.lineComment, err = b.take('-'); err != nil {
				return err
			}
			b.hasSQL = b.hasSQL || !b.lineComment
		case ch == ';':
			if err := b.flush(ctx, s, true); err != nil {
				return err
			}
		case ch == '\'' || ch == '"' || ch == '\x60' || ch == '[':
			b.hasSQL = true
			b.quote = ch
			if ch == '[' {
				b.quote = ']'
			}
		case ch != ' ' && ch != '\n' && ch != '\r' && ch != '\t' && ch != '\f':
			b.hasSQL = true
		}
	}
	if b.hasSQL {
		return b.flush(ctx, s, false)
	}
	return nil
}
func (b *batch) flush(ctx context.Context, s *session, terminated bool) error {
	text := b.text.String()
	toks, complete, err := sqlconn.Lex(s.store.c, text)
	if err != nil {
		return err
	}
	if terminated && !complete {
		if isTriggerStatement(toks) {
			return nil
		}
		return fail(Unsupported, "unsupported compound statement")
	}
	b.text.Reset()
	b.hasSQL = false
	if b.onStmt != nil {
		return b.onStmt(text, toks)
	}
	return s.statement(ctx, text, toks)
}

func isTriggerStatement(toks []string) bool {
	if len(toks) < 2 || admit.Fold(toks[0]) != "create" {
		return false
	}
	t1 := admit.Fold(toks[1])
	if t1 == "trigger" {
		return true
	}
	return len(toks) >= 3 && (t1 == "temp" || t1 == "temporary") && admit.Fold(toks[2]) == "trigger"
}
