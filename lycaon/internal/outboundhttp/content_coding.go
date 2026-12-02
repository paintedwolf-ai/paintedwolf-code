package outboundhttp

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"strings"
)

// DecodingError reports an unsupported or malformed HTTP content coding.
type DecodingError struct {
	Coding string
	Err    error
}

func (e *DecodingError) Error() string {
	if e.Err == nil {
		return "Unrecognized content encoding type: " + e.Coding
	}
	return "Error while processing content unencoding: " + e.Err.Error()
}

func (e *DecodingError) Unwrap() error { return e.Err }

// DecodeContent undoes the received Content-Encoding fields last coding first.
// Decoder initialization is lazy so a response head never waits for body bytes.
func DecodeContent(headers []Header, source io.Reader, maximum int64) (io.ReadCloser, error) {
	var codings []string
	for _, h := range headers {
		if !strings.EqualFold(h.Name, "Content-Encoding") {
			continue
		}
		for _, part := range strings.Split(h.Value, ",") {
			coding := strings.ToLower(strings.TrimSpace(part))
			switch coding {
			case "", "identity":
			case "gzip", "x-gzip", "deflate":
				codings = append(codings, coding)
			default:
				return nil, &DecodingError{Coding: coding}
			}
		}
	}
	d := &decodedBody{Reader: source}
	for i := len(codings) - 1; i >= 0; i-- {
		layer := &codingReader{source: d.Reader, coding: codings[i]}
		d.layers = append(d.layers, layer)
		d.Reader = LimitBody(layer, maximum)
	}
	return d, nil
}

type decodedBody struct {
	io.Reader
	layers []*codingReader
}

func (d *decodedBody) Close() error {
	var err error
	for i := len(d.layers) - 1; i >= 0; i-- {
		if r := d.layers[i].decoder; r != nil {
			err = errors.Join(err, r.Close())
		}
	}
	return err
}

type codingReader struct {
	source  io.Reader
	coding  string
	decoder io.ReadCloser
}

func (c *codingReader) Read(p []byte) (int, error) {
	var err error
	if c.decoder == nil {
		c.decoder, err = c.open()
		if err != nil {
			return 0, &DecodingError{Coding: c.coding, Err: err}
		}
	}
	n, err := c.decoder.Read(p)
	if err != nil && err != io.EOF {
		err = &DecodingError{Coding: c.coding, Err: err}
	}
	return n, err
}

func (c *codingReader) open() (io.ReadCloser, error) {
	if c.coding != "deflate" {
		return gzip.NewReader(c.source)
	}
	// Deflate responses use either RFC 1950 framing or the raw RFC 1951 stream.
	r := bufio.NewReader(c.source)
	h, err := r.Peek(2)
	if err != nil {
		return nil, fmt.Errorf("read deflate header: %w", err)
	}
	if h[0]&15 == 8 && h[0]>>4 <= 7 && (uint16(h[0])<<8|uint16(h[1]))%31 == 0 {
		return zlib.NewReader(r)
	}
	return flate.NewReader(r), nil
}
