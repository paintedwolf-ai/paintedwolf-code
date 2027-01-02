package httpaction

import (
	"context"
	"io"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/secretcap"
)

// reportOrigin reports where a streamed response comes from before its reader
// gets any of it. What a broken transfer delivered then has its origin too.
func (opts ExchangeOptions) reportOrigin(ctx context.Context, secrets *secretcap.Resolution, spec requestSpec) func(outboundhttp.ResponseHead, io.Reader) error {
	if opts.StreamBody == nil {
		return nil
	}
	return func(head outboundhttp.ResponseHead, body io.Reader) error {
		urls := externalObservedURLs(secrets, spec, head.FinalURL, head.Redirects)
		evidence.ReportExchangeProvenance(ctx, evidence.ExchangeProvenance{External: len(urls) > 0, ObservedURLs: urls, AnyOutput: true})
		return opts.StreamBody(head, body)
	}
}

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
