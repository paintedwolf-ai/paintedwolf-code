package literal

import (
	"encoding/base64"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// base64Width is the GNU -w or BSD -b wrap column; zero disables wrapping.
func (inv *invocation) base64Width() (int64, error) {
	value, which := inv.lastOf("-w", "-b")
	if which == "" {
		return 76, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 {
		return 0, inv.usage(value, "nonnegative wrap width for "+which)
	}
	return n, nil
}

func runBase64(inv *invocation) error {
	width, err := inv.base64Width()
	if err != nil {
		return err
	}
	in, err := inv.singleInput()
	if err != nil || in == nil {
		return err
	}
	if memory := inv.owners.Revisions.Memory; memory != nil {
		release, err := memory.Reserve(inv.ctx, 64<<10)
		if err != nil {
			return err
		}
		defer release()
	}
	input := in.reader()
	var chunk [32 << 10]byte
	if inv.flag("-d") {
		if marks := inv.request.Marks; marks != nil {
			refusal := toolrejection.RejectInvalidArguments(policycode.SecretValueOpaque, map[string]any{"opaque_operation": "base64 -d"})
			input = marks.GuardInput(commandprogram.Streams{Input: input}, refusal).Input
		}
		_, err = io.CopyBuffer(inv.out, base64.NewDecoder(base64.StdEncoding.Strict(), base64WhitespaceReader{input}), chunk[:])
		var corrupt base64.CorruptInputError
		if errors.As(err, &corrupt) || errors.Is(err, io.ErrUnexpectedEOF) {
			inv.fail(1, "", "invalid input")
			return nil
		}
		return err
	}
	if inv.request.Marks == nil {
		return encodeBase64(inv.out, input, width, chunk[:])
	}
	return inv.encodeMarked(input, width, chunk[:])
}

// encodeMarked encodes what comes before the first secret as it arrives. All
// that follows depends on the value's length, so it becomes one text that is
// encoded where the value is put in.
func (inv *invocation) encodeMarked(input io.Reader, width int64, chunk []byte) error {
	plain := commandprogram.NewPlainStart(input)
	group := &base64Group{r: plain}
	wrapped := &base64WrapWriter{out: inv.out, width: width}
	encoder := base64.NewEncoder(base64.StdEncoding, wrapped)
	if _, err := io.CopyBuffer(encoder, group, chunk); err != nil {
		return err
	}
	if !plain.Found {
		return closeBase64(encoder, wrapped)
	}
	rest, release, err := inv.readHeld(plain.Rest())
	if err != nil {
		return err
	}
	defer release()
	column := wrapped.column
	line := inv.request.Marks.Encode(string(group.open)+rest, func(value string) (string, error) {
		var out strings.Builder
		wrapped := &base64WrapWriter{out: &out, width: width, column: column}
		encoder := base64.NewEncoder(base64.StdEncoding, wrapped)
		_, err := io.WriteString(encoder, value)
		if err == nil {
			err = encoder.Close()
		}
		return strings.TrimSuffix(out.String(), "\n"), err
	})
	if width > 0 {
		line += "\n"
	}
	_, err = io.WriteString(inv.out, line)
	return err
}

// readHeld reads all of r within the limit of a stream.
func (inv *invocation) readHeld(r io.Reader) (_ string, release func(), finalErr error) {
	const step = 1 << 20
	var leases []func()
	release = func() {
		for _, lease := range leases {
			lease()
		}
	}
	defer func() {
		if finalErr != nil {
			release()
		}
	}()
	maximum := inv.owners.limit("stream_bytes")
	var held strings.Builder
	for {
		if memory := inv.owners.Revisions.Memory; memory != nil {
			// The text, its growth and the text made from it.
			lease, err := memory.Reserve(inv.ctx, 4*step)
			if err != nil {
				return "", nil, err
			}
			leases = append(leases, lease)
		}
		n, err := io.CopyN(&held, r, step)
		if int64(held.Len()) > maximum {
			return "", nil, tools.CommandLimitExceeded("stream_bytes", maximum, int64(held.Len()))
		}
		if errors.Is(err, io.EOF) {
			return held.String(), release, nil
		}
		if err != nil || n == 0 {
			return "", nil, err
		}
	}
}

// base64Group keeps the bytes read since the last whole group of three.
type base64Group struct {
	r    io.Reader
	open []byte
}

func (g *base64Group) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	open := append(g.open, p[:n]...)
	g.open = append([]byte(nil), open[len(open)-len(open)%3:]...)
	return n, err
}

func encodeBase64(out io.Writer, input io.Reader, width int64, chunk []byte) error {
	wrapped := &base64WrapWriter{out: out, width: width}
	encoder := base64.NewEncoder(base64.StdEncoding, wrapped)
	_, err := io.CopyBuffer(encoder, input, chunk)
	if err != nil {
		return err
	}
	return closeBase64(encoder, wrapped)
}

func closeBase64(encoder io.Closer, wrapped *base64WrapWriter) error {
	err := encoder.Close()
	if err == nil && wrapped.width > 0 && wrapped.column > 0 {
		_, err = wrapped.out.Write([]byte{'\n'})
	}
	return err
}

type base64WhitespaceReader struct{ io.Reader }

func (r base64WhitespaceReader) Read(p []byte) (int, error) {
	for {
		n, err := r.Reader.Read(p)
		kept := 0
		for _, c := range p[:n] {
			switch c {
			case ' ', '\t', '\n', '\r', '\v', '\f':
			default:
				p[kept] = c
				kept++
			}
		}
		if kept > 0 || err != nil {
			return kept, err
		}
	}
}

type base64WrapWriter struct {
	out           io.Writer
	width, column int64
}

func (w *base64WrapWriter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n := len(p)
		if w.width > 0 {
			n = int(min(int64(n), w.width-w.column))
		}
		written, err := w.out.Write(p[:n])
		total += written
		w.column += int64(written)
		if err != nil {
			return total, err
		}
		if written != n {
			return total, io.ErrShortWrite
		}
		p = p[n:]
		if w.width > 0 && w.column == w.width {
			if _, err = w.out.Write([]byte{'\n'}); err != nil {
				return total, err
			}
			w.column = 0
		}
	}
	return total, nil
}
