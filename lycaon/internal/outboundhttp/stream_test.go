package outboundhttp

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/testutil"
)

func streamRequest(server *httptest.Server) Request {
	return Request{Class: egressclass.AgentHTTPRequest, URL: server.URL, AllowAddress: allowLoopback}
}

// V6 formerly delivered 12, 11, and 64 bytes respectively with a limit of 10.
func TestStreamExactLimit(t *testing.T) {
	for _, size := range []int{4, 11, 64} {
		for _, length := range []int{10, 100} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, strings.Repeat("x", length))
			}))
			in := streamRequest(server)
			in.MaxBodyBytes = 10
			total := 0
			in.StreamBody = func(_ ResponseHead, r io.Reader) error {
				p := make([]byte, size)
				for {
					n, err := r.Read(p)
					total += n
					if err != nil {
						return nil
					} // The sender still owns transfer errors.
				}
			}
			res, err := Do(t.Context(), in)
			server.Close()
			var oversized *BodyTooLargeError
			if total != 10 || (length == 10 && (err != nil || !res.BodyComplete)) || (length > 10 && !errors.As(err, &oversized)) {
				t.Fatalf("buffer %d body %d: delivered %d, complete %v, error %v", size, length, total, res.BodyComplete, err)
			}
		}
	}
}

func TestStreamHeadAndLiveLines(t *testing.T) {
	t.Parallel()
	for _, version := range []int{1, 2} {
		for _, coding := range []string{"identity", "gzip"} {
			t.Run(fmt.Sprintf("HTTP%d/%s", version, coding), func(t *testing.T) {
				t.Parallel()
				headSeen := make(chan struct{})
				lineSeen := make(chan struct{}, 3)
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Encoding", coding)
					w.WriteHeader(http.StatusCreated)
					w.(http.Flusher).Flush()
					select {
					case <-headSeen:
					case <-r.Context().Done():
						return
					}
					var writer io.Writer = w
					var compressed *gzip.Writer
					if coding == "gzip" {
						compressed = gzip.NewWriter(w)
						writer = compressed
						defer compressed.Close()
					}
					for range 3 {
						_, _ = io.WriteString(writer, "line\n")
						if compressed != nil {
							_ = compressed.Flush()
						}
						w.(http.Flusher).Flush()
						select {
						case <-lineSeen:
						case <-r.Context().Done():
							return
						}
					}
				}))
				server.EnableHTTP2 = version == 2
				server.StartTLS()
				defer server.Close()
				in := streamRequest(server)
				roots := x509.NewCertPool()
				roots.AddCert(server.Certificate())
				in.TLS = &ClientTLS{Roots: roots}
				in.Timeout = Within(2 * time.Second)
				in.StreamBody = func(head ResponseHead, r io.Reader) error {
					close(headSeen)
					if !strings.HasPrefix(head.StatusLine, fmt.Sprintf("HTTP/%d.", version)) || head.Status != 201 || !slices.Contains(head.Headers, Header{"Content-Encoding", coding}) {
						return errors.New("wrong head")
					}
					lines := bufio.NewReader(r)
					for range 3 {
						line, err := lines.ReadString('\n')
						if err != nil {
							return err
						}
						if line != "line\n" {
							return errors.New("wrong live line")
						}
						lineSeen <- struct{}{}
					}
					_, err := io.Copy(io.Discard, lines)
					return err
				}
				_, err := Do(t.Context(), in)
				testutil.FailErr(t, "read each flushed line", err)
			})
		}
	}
}

func TestStreamWithoutRepresentation(t *testing.T) {
	for _, code := range []int{200, 204, 304} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "99999999999")
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(code)
		}))
		in := streamRequest(server)
		if code == 200 {
			in.Method = http.MethodHead
		}
		in.MaxBodyBytes = 1 << 20
		calls := 0
		in.StreamBody = func(head ResponseHead, r io.Reader) error {
			calls++
			if head.Status != code || (in.Method == http.MethodHead && !slices.Contains(head.Headers, Header{"Content-Length", "99999999999"})) {
				return errors.New("missing response metadata")
			}
			n, err := r.Read(make([]byte, 1))
			if n != 0 || err != io.EOF {
				return errors.New("expected empty response")
			}
			return nil
		}
		res, err := Do(t.Context(), in)
		server.Close()
		if err != nil || calls != 1 || res.Bytes != 0 || !res.BodyComplete {
			t.Fatalf("status %d, calls %d, bytes %d, complete %v, error %v", code, calls, res.Bytes, res.BodyComplete, err)
		}
	}
}

func TestStreamCancellationAndEarlyReturn(t *testing.T) {
	for _, cancelRead := range []bool{false, true} {
		disconnected := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "first\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(disconnected)
		}))
		ctx, cancel := context.WithCancel(t.Context())
		in := streamRequest(server)
		in.StreamBody = func(_ ResponseHead, r io.Reader) error {
			_, err := io.ReadFull(r, make([]byte, 6))
			if err != nil || !cancelRead {
				return err
			}
			time.AfterFunc(30*time.Millisecond, cancel)
			_, err = r.Read(make([]byte, 1))
			if !errors.Is(err, context.Canceled) {
				t.Errorf("pending read error = %v", err)
			}
			return err
		}
		res, err := Do(ctx, in)
		select {
		case <-disconnected:
		case <-time.After(100 * time.Millisecond):
			t.Error("connection stayed open")
		}
		cancel()
		server.Close()
		if cancelRead && !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel error = %v", err)
		}
		if !cancelRead && (err != nil || res.BodyComplete || res.Bytes != 6 || res.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("first\n")))) {
			t.Fatalf("early return facts = %+v, error %v", res, err)
		}
	}
}

func TestStreamIdleTimeout(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"continuing", "stall", "buffered", "head"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "head" {
					<-r.Context().Done()
					return
				}
				for range 13 {
					_, _ = io.WriteString(w, "x")
					w.(http.Flusher).Flush()
					if mode == "stall" {
						<-r.Context().Done()
						return
					}
					select {
					case <-r.Context().Done():
						return
					case <-time.After(400 * time.Millisecond):
					}
				}
			}))
			defer server.Close()
			in := streamRequest(server)
			in.Timeout = Within(time.Second)
			if mode != "buffered" {
				in.StreamBody = func(_ ResponseHead, r io.Reader) error { _, err := io.Copy(io.Discard, r); return err }
			}
			start := time.Now()
			res, err := Do(t.Context(), in)
			if mode == "continuing" {
				if err != nil || res.Bytes != 13 {
					t.Fatalf("continuing body bytes %d, error %v", res.Bytes, err)
				}
				return
			}
			var timeout net.Error
			if !errors.As(err, &timeout) || !timeout.Timeout() || time.Since(start) < time.Second || time.Since(start) > 2*time.Second {
				t.Fatalf("timeout after %s: %v", time.Since(start), err)
			}
		})
	}
}

func TestStreamContentCoding(t *testing.T) {
	plain := bytes.Repeat([]byte("ab"), 1<<20)
	pack := func(body []byte, coding string) []byte {
		b := new(bytes.Buffer)
		var w io.WriteCloser
		if coding == "deflate" {
			w = zlib.NewWriter(b)
		} else {
			w = gzip.NewWriter(b)
		}
		_, err := w.Write(body)
		testutil.FailErr(t, "encode body", err)
		testutil.FailErr(t, "finish encoding", w.Close())
		return b.Bytes()
	}
	gzipBody := pack(plain, "gzip")
	deflateBody := pack(plain, "deflate")
	cases := []struct {
		name, coding string
		wire         []byte
		limit        int64
		want         int
		kind         string
	}{
		{"empty gzip", "gzip", nil, 3 << 20, 0, ""},
		{"empty deflate", "deflate", nil, 3 << 20, 0, ""},
		{"invalid gzip", "gzip", []byte("plain bytes"), 3 << 20, 0, "decode"},
		{"truncated header", "gzip", []byte{0x1f}, 3 << 20, 0, "decode"},
		{"gzip", "gzip", gzipBody, 3 << 20, len(plain), ""},
		{"deflate", "deflate", deflateBody, 3 << 20, len(plain), ""},
		{"nested", "gzip, gzip", pack(gzipBody, "gzip"), 3 << 20, len(plain), ""},
		{"unsupported-br", "br", plain, 3 << 20, 0, "decode"},
		{"unsupported-zstd", "zstd", plain, 3 << 20, 0, "decode"},
		{"truncated", "gzip", gzipBody[:len(gzipBody)-5], 3 << 20, len(plain), "decode"},
		{"truncated deflate", "deflate", deflateBody[:len(deflateBody)-2], 3 << 20, len(plain), "decode"},
		{"expanded", "gzip", gzipBody, 1 << 20, 1 << 20, "limit"},
		{"length", "", plain[:1<<20+1], 1 << 20, 0, "length"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Accept-Encoding") != "gzip, deflate" {
					t.Error("did not override Accept-Encoding")
				}
				w.Header().Set("Content-Encoding", tc.coding)
				w.Header().Set("Content-Length", strconv.Itoa(len(tc.wire)))
				_, _ = w.Write(tc.wire)
			}))
			defer server.Close()
			in := streamRequest(server)
			in.MaxBodyBytes = tc.limit
			in.OriginHeaders = []Header{{"Accept-Encoding", "br"}}
			var got []byte
			calls := 0
			in.StreamBody = func(head ResponseHead, r io.Reader) error {
				calls++
				if !slices.Contains(head.Headers, Header{"Content-Length", strconv.Itoa(len(tc.wire))}) {
					return errors.New("missing wire length")
				}
				var err error
				got, err = io.ReadAll(r)
				return err
			}
			res, err := Do(t.Context(), in)
			var oversized *BodyTooLargeError
			var decode *DecodingError
			if !bytes.Equal(got, plain[:tc.want]) {
				t.Fatalf("decoded bytes = %d, want %d", len(got), tc.want)
			}
			switch tc.kind {
			case "limit", "length":
				if !errors.As(err, &oversized) || (tc.kind == "length" && calls != 0) {
					t.Fatalf("limit calls %d, err %v", calls, err)
				}
			case "decode":
				if !errors.As(err, &decode) || res.BodyComplete {
					t.Fatalf("decoding error = %v; complete = %v", err, res.BodyComplete)
				}
			default:
				if err != nil || !res.BodyComplete || res.Bytes != int64(len(tc.wire)) || res.SHA256 != fmt.Sprintf("%x", sha256.Sum256(tc.wire)) {
					t.Fatalf("wire digest or count did not match; error %v", err)
				}
			}
		})
	}
}

func TestGzipKeepsTransportFailure(t *testing.T) {
	var encoded bytes.Buffer
	writer := gzip.NewWriter(&encoded)
	_, err := writer.Write([]byte("decoded"))
	testutil.FailErr(t, "write gzip fixture", err)
	testutil.FailErr(t, "close gzip fixture", writer.Close())
	for _, failure := range []error{context.DeadlineExceeded, syscall.ECONNRESET} {
		for _, cut := range []int{0, encoded.Len() - 4} {
			t.Run(fmt.Sprintf("%s/cut=%d", failure, cut), func(t *testing.T) {
				source := io.MultiReader(bytes.NewReader(encoded.Bytes()[:cut]), iotest.ErrReader(failure))
				decoded, err := DecodeContent([]Header{{Name: "Content-Encoding", Value: "gzip"}}, source, 1024)
				testutil.FailErr(t, "prepare gzip reader", err)
				defer decoded.Close()
				_, err = io.ReadAll(decoded)
				var coding *DecodingError
				if !errors.Is(err, failure) || errors.As(err, &coding) {
					t.Fatalf("read error = %v, want transfer failure %v", err, failure)
				}
			})
		}
	}
}
