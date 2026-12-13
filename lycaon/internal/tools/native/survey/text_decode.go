package survey

import (
	"bufio"
	"io"

	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

func summaryDecodedReader(reader io.Reader) io.Reader {
	buffered := bufio.NewReaderSize(reader, 64*1024)
	prefix, _ := buffered.Peek(3)
	if len(prefix) >= 2 && prefix[0] == 0xff && prefix[1] == 0xfe {
		return transform.NewReader(buffered, unicode.UTF16(unicode.LittleEndian, unicode.ExpectBOM).NewDecoder())
	}
	if len(prefix) >= 2 && prefix[0] == 0xfe && prefix[1] == 0xff {
		return transform.NewReader(buffered, unicode.UTF16(unicode.BigEndian, unicode.ExpectBOM).NewDecoder())
	}
	if len(prefix) >= 3 && prefix[0] == 0xef && prefix[1] == 0xbb && prefix[2] == 0xbf {
		_, _ = buffered.Discard(3)
	}
	return buffered
}
