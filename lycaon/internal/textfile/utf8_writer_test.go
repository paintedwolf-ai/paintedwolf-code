package textfile

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/lycaon/lycaon/internal/testutil"
)

// The streaming writer and the whole-text encoder state the same bytes,
// however the text is divided, and the streaming reader returns the text.
func TestUTF8WriterMatchesTheEncoder(t *testing.T) {
	for _, encoding := range []string{UTF8, UTF8BOM, UTF16LE, UTF16LEBOM, UTF16BE, UTF16BEBOM} {
		for _, text := range []string{"", "plain\r\n", "Grüße 😀\n日本"} {
			want, _ := encodeUnchecked(text, encoding)
			var got bytes.Buffer
			w, err := NewUTF8Writer(&got, encoding)
			testutil.FailErr(t, "NewUTF8Writer failed", err)
			if _, err := io.Copy(struct{ io.Writer }{w}, iotest.OneByteReader(strings.NewReader(text))); err != nil {
				testutil.FailErr(t, "io.Copy failed", err)
			}
			if err := w.Close(); err != nil || !bytes.Equal(got.Bytes(), want) {
				t.Errorf("%s of %q = %x (%v), want %x", encoding, text, got.Bytes(), err, want)
			}
			reader, err := NewUTF8Reader(&got, encoding)
			testutil.FailErr(t, "NewUTF8Reader failed", err)
			if back, err := io.ReadAll(reader); err != nil || string(back) != text {
				t.Errorf("%s read back %q (%v), want %q", encoding, back, err, text)
			}
		}
	}
}

// Bytes that are no text pass through UTF-8 and stop UTF-16.
func TestUTF8WriterRefusesWhatUTF16CannotSay(t *testing.T) {
	for encoding, fails := range map[string]bool{UTF8: false, UTF8BOM: false, UTF16LEBOM: true, UTF16BEBOM: true} {
		for _, raw := range []string{"a\xffb", "cut \xe6\x97"} {
			w, err := NewUTF8Writer(io.Discard, encoding)
			testutil.FailErr(t, "NewUTF8Writer failed", err)
			_, err = w.Write([]byte(raw))
			if closed := w.Close(); err == nil {
				err = closed
			}
			if (err != nil) != fails {
				t.Errorf("%s of %q: %v", encoding, raw, err)
			}
		}
	}
}
