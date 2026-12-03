package outboundhttp

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"net/http"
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
		layer := &codingReader{source: codingInput{Reader: d.Reader}, coding: codings[i]}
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
	source  codingInput
	coding  string
	decoder io.ReadCloser
}

// Keep an underlying transfer failure distinct from malformed encoded data.
type codingInput struct {
	io.Reader
	failure error
}

func (r *codingInput) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.failure = err
	}
	return n, err
}

func (c *codingReader) classify(err error) error {
	if c.source.failure != nil && errors.Is(err, c.source.failure) {
		return c.source.failure
	}
	return &DecodingError{Coding: c.coding, Err: err}
}

func (c *codingReader) Read(p []byte) (int, error) {
	if c.decoder == nil {
		decoder, err := c.open()
		if err != nil {
			return 0, c.classify(err)
		}
		c.decoder = decoder
	}
	n, err := c.decoder.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = c.classify(err)
	}
	return n, err
}

func (c *codingReader) open() (io.ReadCloser, error) {
	r := bufio.NewReader(&c.source)
	if _, err := r.Peek(1); err != nil {
		if err == io.EOF {
			return http.NoBody, nil
		}
		return nil, err
	}
	if c.coding != "deflate" {
		return gzip.NewReader(r)
	}
	// Deflate responses use either RFC 1950 framing or the raw RFC 1951 stream.
	h, err := r.Peek(2)
	if err != nil {
		return nil, fmt.Errorf("read deflate header: %w", err)
	}
	if h[0]&15 == 8 && h[0]>>4 <= 7 && (uint16(h[0])<<8|uint16(h[1]))%31 == 0 {
		return zlib.NewReader(r)
	}
	return flate.NewReader(r), nil
}
