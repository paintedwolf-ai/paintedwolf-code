package pythonhttp

import (
	"context"
	"encoding/base64"
	"errors"
	"io"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// The native callback owns the response reader. Only a guest pull starts a read.
type guestStreamHandle struct {
	destination string // Protected by the adapter mutex.
	// The exchange publishes its final wire count before closing done.
	wireBytes int64
	pulls     chan guestPull
	cancel    context.CancelCauseFunc
	done      chan struct{}
}

type guestPull struct {
	size  int
	reply chan GuestHTTPStreamChunk
}

func (h *guestStreamHandle) serve(ctx context.Context, body io.Reader, target string) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case pull := <-h.pulls:
			data := make([]byte, pull.size)
			n, err := body.Read(data)
			chunk := GuestHTTPStreamChunk{DataBase64: base64.StdEncoding.EncodeToString(data[:n])}
			if err != nil {
				chunk.EOF = errors.Is(err, io.EOF)
				if !chunk.EOF {
					chunk.Error = guestTransferErrorAt(err, target)
					chunk.PartialFailure = true
					var decode *outboundhttp.DecodingError
					chunk.Timeout = errors.Is(err, context.DeadlineExceeded)
					chunk.DecodingError = !chunk.Timeout && errors.As(err, &decode)
				}
			}
			pull.reply <- chunk
			if err != nil {
				if chunk.EOF {
					return nil
				}
				return err
			}
		}
	}
}

func guestTransferErrorAt(err error, target string) string {
	return pythonruntime.HTTPRequestReason(target, guestTransferError(err))
}

func guestTransferError(err error) string {
	var limit *outboundhttp.BodyTooLargeError
	if errors.As(err, &limit) {
		return limit.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "HTTP request timed out"
	}
	var decode *outboundhttp.DecodingError
	if errors.As(err, &decode) {
		return "HTTP response content decoding failed"
	}
	return "HTTP request failed"
}
