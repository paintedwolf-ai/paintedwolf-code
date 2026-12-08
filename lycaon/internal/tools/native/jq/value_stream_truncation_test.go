package jq

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

// Every proper prefix of a composite or string document ends inside a value;
// the same prefix followed by a byte JSON never accepts is malformed instead.
func TestValueStreamSeparatesTruncationFromMalformedInput(t *testing.T) {
	documents := []string{
		`{"a":[1,"b",true,null,{"c":-2.5e3}],"d":{}}`,
		`["x",[[]],{"k":"v"}]`,
		`"text with \"escapes\""`,
	}
	readers := map[string]func([]byte) io.Reader{
		"whole":    func(b []byte) io.Reader { return bytes.NewReader(b) },
		"one byte": func(b []byte) io.Reader { return iotest.OneByteReader(bytes.NewReader(b)) },
	}
	for _, document := range documents {
		for cut := 1; cut < len(document); cut++ {
			prefix := document[:cut]
			for name, reader := range readers {
				for _, tail := range []string{"", " \n\t"} {
					_, err := NewValueStream(reader([]byte(prefix + tail))).Decode()
					if !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatalf("%s %q: err = %v, want io.ErrUnexpectedEOF", name, prefix+tail, err)
					}
				}
				_, err := NewValueStream(reader([]byte(prefix + "#"))).Decode()
				var syntax *json.SyntaxError
				if errors.Is(err, io.ErrUnexpectedEOF) || !errors.As(err, &syntax) {
					t.Fatalf("%s %q: err = %v, want a syntax error", name, prefix+"#", err)
				}
			}
		}
	}
}
