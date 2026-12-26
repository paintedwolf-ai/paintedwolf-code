package textutil

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/tools"
)

// xargsSyntax is how standard input divides into items: the bytes that end
// one, and whether quotes, backslashes, leading space and the end marker mean
// something or are text. Every option combination reads through it.
type xargsSyntax struct {
	ends    string
	quoting bool
	// marker is the item that ends the input, unless empty.
	marker string
}

// quotesAsText names the options for input whose quotes are part of its items.
const quotesAsText = "-0 or -d '\\n', which read quotes as text"

// xargsInput keeps one bounded item and the quoting state between reads.
type xargsInput struct {
	inv             *invocation
	ctx             context.Context
	reader          *bufio.Reader
	syntax          xargsSyntax
	read            int64
	ended, blankEnd bool
}

type xargsItem struct {
	value            string
	present, lineEnd bool
}

func (x xargsRun) input(plan xargsPlan) (*xargsInput, error) {
	if !plan.syntax.quoting && plan.syntax.marker != "" {
		if _, err := io.WriteString(x.inv.streams.Error, "xargs: warning: the -E option has no effect if -0 or -d is used.\n\n"); err != nil {
			return nil, err
		}
	}
	if err := x.inv.reserve(64<<10 + 2*x.inv.limit("argument_bytes")); err != nil {
		return nil, err
	}
	return &xargsInput{inv: x.inv, ctx: x.inv.ctx, reader: bufio.NewReaderSize(x.inv.streams.Input, 64<<10), syntax: plan.syntax}, nil
}

func (in *xargsInput) readByte() (byte, error) {
	if err := in.ctx.Err(); err != nil {
		return 0, err
	}
	b, err := in.reader.ReadByte()
	if err == nil {
		in.read++
		if maximum := in.inv.limit("stream_throughput_bytes"); in.read > maximum {
			return 0, tools.CommandLimitExceeded("stream_throughput_bytes", maximum, in.read)
		}
	}
	return b, err
}

func (in *xargsInput) next() (xargsItem, error) {
	if in.ended {
		return xargsItem{}, io.EOF
	}
	var item strings.Builder
	present, quote := !in.syntax.quoting, byte(0)
	for {
		b, err := in.readByte()
		escaped := err == nil && in.syntax.quoting && quote == 0 && b == '\\'
		if escaped {
			b, err = in.readByte()
		}
		if errors.Is(err, io.EOF) {
			return in.last(item.String(), quote)
		}
		if err != nil {
			return xargsItem{}, err
		}
		if in.syntax.quoting && !escaped {
			switch {
			case quote != 0 && b == quote:
				quote = 0
				continue
			case quote != 0 && b == '\n':
				return xargsItem{}, in.inv.usage(in.inv.commandWord(), "input with each quote closed on its line, or "+quotesAsText)
			case quote == 0 && (b == '\'' || b == '"'):
				quote, present, in.blankEnd = b, true, false
				continue
			case !present && strings.IndexByte(" \t\v\f\r", b) >= 0:
				in.blankEnd = in.blankEnd || b == ' ' || b == '\t'
				continue
			}
		}
		if quote == 0 && !escaped && strings.IndexByte(in.syntax.ends, b) >= 0 {
			return in.item(item.String(), present, b), nil
		}
		if maximum := in.inv.limit("argument_bytes"); int64(item.Len()+1) > maximum {
			return xargsItem{}, tools.CommandLimitExceeded("argument_bytes", maximum, int64(item.Len()+1))
		}
		item.WriteByte(b)
		present, in.blankEnd = true, false
	}
}

// last settles input that ends inside an item, which counts only if it holds
// something: a terminator ends an empty one.
func (in *xargsInput) last(value string, quote byte) (xargsItem, error) {
	in.ended = true
	switch {
	case quote != 0:
		return xargsItem{}, in.inv.usage(in.inv.commandWord(), "input with each quote closed, or "+quotesAsText)
	case value == "" || in.marks(value):
		return xargsItem{}, io.EOF
	}
	return xargsItem{value: value, present: true, lineEnd: true}, nil
}

// item settles an item at the byte that ends it. A blank that ends a line
// continues it as far as the next item, over lines that hold none.
func (in *xargsInput) item(value string, present bool, end byte) xargsItem {
	if present && in.marks(value) {
		in.ended = true
		return xargsItem{}
	}
	in.blankEnd = in.blankEnd || in.syntax.quoting && (end == ' ' || end == '\t')
	return xargsItem{value: value, present: present, lineEnd: !in.blankEnd}
}

func (in *xargsInput) marks(value string) bool {
	return in.syntax.quoting && in.syntax.marker != "" && value == in.syntax.marker
}
