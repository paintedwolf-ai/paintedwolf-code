package textfile

import (
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// UTF8Writer is the streaming reverse of UTF8Reader: it takes UTF-8 text and
// writes the declared representation, its byte order mark first. UTF-8 output
// keeps bytes that are no valid text; UTF-16 has no spelling for them.
type UTF8Writer struct {
	output   io.Writer
	encoding string
	pending  []byte
}

// NewUTF8Writer writes to output in encoding. Close completes the text.
func NewUTF8Writer(output io.Writer, encoding string) (*UTF8Writer, error) {
	if _, ok := encodedSize("", encoding); !ok {
		return nil, ErrUnsupported
	}
	return &UTF8Writer{output: output, encoding: encoding}, nil
}

func (w *UTF8Writer) Write(p []byte) (int, error) {
	if err := w.mark(); err != nil {
		return 0, err
	}
	if w.encoding == UTF8 {
		return w.output.Write(p)
	}
	text := slices.Concat(w.pending, p)
	end := len(text)
	for back := 1; back <= min(len(text), utf8.UTFMax-1); back++ {
		if last := text[len(text)-back:]; utf8.RuneStart(last[0]) {
			if !utf8.FullRune(last) {
				end = len(text) - back
			}
			break
		}
	}
	if !utf8.Valid(text[:end]) {
		return 0, ErrUnsupported
	}
	encoded := encodeUTF16(string(text[:end]), w.encoding == UTF16BE, false)
	w.pending = append([]byte(nil), text[end:]...)
	if _, err := w.output.Write(encoded); err != nil {
		return 0, err
	}
	return len(p), nil
}

// mark writes the byte order mark once and leaves the encoding without it.
func (w *UTF8Writer) mark() error {
	plain, marked := strings.CutSuffix(w.encoding, "-bom")
	if !marked {
		return nil
	}
	mark, _ := encodeUnchecked("", w.encoding)
	w.encoding = plain
	_, err := w.output.Write(mark)
	return err
}

// Close reports text that ends inside a character. It leaves output open.
func (w *UTF8Writer) Close() error {
	if err := w.mark(); err != nil {
		return err
	}
	if len(w.pending) > 0 {
		return ErrUnsupported
	}
	return nil
}
