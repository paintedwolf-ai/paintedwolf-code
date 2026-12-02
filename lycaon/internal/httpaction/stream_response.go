package httpaction

import (
	"io"

	"github.com/lycaon/lycaon/internal/outboundhttp"
)

// A reference can be longer than its value, so the released bytes have their
// own limit after the native client's wire and decoded-byte limits.
func (opts ExchangeOptions) streamResponse() func(outboundhttp.ResponseHead, io.Reader) error {
	if opts.StreamBody == nil || opts.EchoScreen == nil {
		return opts.StreamBody
	}
	return func(head outboundhttp.ResponseHead, decoded io.Reader) error {
		limit := opts.MaxBodyBytes
		if limit <= 0 {
			limit = outboundhttp.DefaultBodyMax
		}
		body := outboundhttp.LimitBody(opts.EchoScreen.Reader(decoded), limit)
		err := opts.StreamBody(head, body)
		if failure := body.Err(); failure != nil {
			return failure
		}
		return err
	}
}
