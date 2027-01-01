package webresearch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptattach/attacherr"
	"github.com/lycaon/lycaon/internal/promptattach/docext"
	"github.com/lycaon/lycaon/internal/promptattach/docformat"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// FetchReadLimits bounds what fetch_url takes into memory.
type FetchReadLimits struct {
	MaxBody  int64
	MaxHTML  int64
	Document docext.Bounds
}

type fetchReadLimitsFile struct {
	MaxBodyBytes int64 `yaml:"max_body_bytes"`
	MaxHTMLBytes int64 `yaml:"max_html_bytes"`
	Document     struct {
		MaxPages             int           `yaml:"max_pages"`
		MaxSlides            int           `yaml:"max_slides"`
		MaxTextBytes         int           `yaml:"max_text_bytes"`
		MaxExpansionRatio    int           `yaml:"max_expansion_ratio"`
		MaxWorkerMemoryBytes int64         `yaml:"max_worker_memory_bytes"`
		MaxParse             time.Duration `yaml:"max_parse"`
	} `yaml:"document"`
}

func (f fetchReadLimitsFile) limits() (FetchReadLimits, error) {
	out := FetchReadLimits{MaxBody: f.MaxBodyBytes, MaxHTML: f.MaxHTMLBytes, Document: docext.Bounds{
		MaxPages: f.Document.MaxPages, MaxSlides: f.Document.MaxSlides, MaxParse: f.Document.MaxParse,
		MaxExpansionRatio: f.Document.MaxExpansionRatio, MaxBodyBytes: f.MaxBodyBytes,
		MaxExtractedBytes: f.Document.MaxTextBytes, MaxWorkerMemoryBytes: f.Document.MaxWorkerMemoryBytes,
	}}
	if out.MaxHTML <= 0 || out.MaxHTML > out.MaxBody {
		return FetchReadLimits{}, errors.New("max_html_bytes must be positive and at most max_body_bytes")
	}
	return out, out.Document.Validate()
}

// unreadableTypeError reports a response that fetch_url does not read.
type unreadableTypeError struct{ contentType, reason string }

func (e *unreadableTypeError) Error() string { return "fetch_url does not read " + e.contentType }

// sniffBytes is how much of a body decides an undeclared type.
const sniffBytes = 512

// readFetchBody reads a response as far as its kind allows: a text up to its
// limit, a document or picture whole or not at all, anything else not.
func readFetchBody(head outboundhttp.ResponseHead, contentType string, r io.Reader, limits FetchReadLimits) (fetchResponse, error) {
	out := fetchResponse{URL: head.FinalURL, Status: head.Status, ContentType: contentType}
	prefix, err := io.ReadAll(io.LimitReader(r, sniffBytes))
	if err != nil {
		return out, err
	}
	class, reason := classifyFetchMIME(contentType, rawURLPath(out.URL), prefix)
	limit := limits.MaxBody
	switch {
	case class == mimeUnsupported || class == mimeBinary:
		return out, &unreadableTypeError{contentType: mediaTypeOnly(contentType), reason: reason}
	case class == mimeTextual && shouldExtractHTML(contentType, string(prefix)):
		limit = limits.MaxHTML
	}
	if class != mimeTextual && declaredLength(head.Headers) > limit {
		return out, FetchBodyTooLargeError{Limit: limit}
	}
	rest, err := io.ReadAll(io.LimitReader(r, max(limit-int64(len(prefix)), 0)+1))
	if err != nil {
		return out, err
	}
	out.Body = append(prefix, rest...)
	if int64(len(out.Body)) <= limit {
		return out, nil
	}
	if class != mimeTextual {
		return out, FetchBodyTooLargeError{Limit: limit}
	}
	out.Body = out.Body[:limit]
	out.Extent = fmt.Sprintf("the first %d bytes of a longer source", limit)
	return out, nil
}

func headerValue(headers []outboundhttp.Header, name string) string {
	for _, header := range headers {
		if strings.EqualFold(header.Name, name) {
			return header.Value
		}
	}
	return ""
}

// declaredLength is the size that the source announced, or zero.
func declaredLength(headers []outboundhttp.Header) int64 {
	length, err := strconv.ParseInt(strings.TrimSpace(headerValue(headers, "Content-Length")), 10, 64)
	if err != nil {
		return 0
	}
	return length
}

// largeConversionBytes is the size from which bodies are converted one at a time.
const largeConversionBytes = 5 << 20

// convert turns a readable body into text. Documents and large pages take
// turns, so that several at once do not add up their memory.
func (crawler *Crawler) convert(ctx context.Context, raw fetchResponse, class mimeClass, limits FetchReadLimits) (FetchURLResult, error) {
	if class == mimeDocument || len(raw.Body) > largeConversionBytes {
		select {
		case crawler.converting <- struct{}{}:
			defer func() { <-crawler.converting }()
		case <-ctx.Done():
			return FetchURLResult{}, ctx.Err()
		}
	}
	if class != mimeDocument {
		return fetchTextResult(raw), nil
	}
	return fetchDocumentResult(ctx, raw, limits.Document)
}

func fetchDocumentResult(ctx context.Context, raw fetchResponse, bounds docext.Bounds) (FetchURLResult, error) {
	format, _ := fetchDocumentFormat(raw.ContentType, rawURLPath(raw.URL), raw.Body)
	mime := docformat.MIME(format)
	unread := func(reason string) error {
		return &toolrejection.ToolReject{Code: policycode.FetchUrlTypeUnsupported, Data: map[string]any{"content_type": mime, "reason": reason}}
	}
	doc, err := docext.New(bounds).Extract(ctx, docext.Request{
		Filename: path.Base(rawURLPath(raw.URL)), MIME: mime, Bytes: raw.Body, LeadingPages: true,
	})
	switch {
	case ctx.Err() != nil:
		return FetchURLResult{}, ctx.Err()
	case attacherr.CodeOf(err) == attacherr.CodeTooLarge:
		return FetchURLResult{}, unread("document_too_complex")
	case err != nil:
		return FetchURLResult{}, unread("document_unreadable")
	case doc.ScannedNoText:
		return FetchURLResult{}, unread("document_without_text")
	}
	extent := ""
	switch {
	case doc.TextCut:
		extent = fmt.Sprintf("the first %d bytes of the document's text", len(doc.Text))
	case doc.UnitsRead < doc.UnitCount:
		extent = fmt.Sprintf("pages 1-%d of %d", doc.UnitsRead, doc.UnitCount)
	}
	return sanitizeFetchResult(FetchURLResult{URL: raw.URL, Status: raw.Status, ContentType: mime, Text: doc.Text, Extent: extent}), nil
}
