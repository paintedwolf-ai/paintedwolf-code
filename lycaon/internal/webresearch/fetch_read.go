package webresearch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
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
		return out, fetchTypeReject(contentType, reason)
	case class == mimeTextual && shouldExtractHTML(contentType, string(prefix)):
		limit = limits.MaxHTML
	}
	// A text that only begins like a document is still a text.
	saidText := strings.HasPrefix(mediaTypeOnly(contentType), "text/")
	if class != mimeTextual && !saidText && declaredLength(head.Headers) > limit {
		return out, FetchBodyTooLargeError{Limit: limit}
	}
	rest, err := io.ReadAll(io.LimitReader(r, max(limit-int64(len(prefix)), 0)+1))
	if err != nil {
		return out, err
	}
	out.Body = slices.Concat(prefix, rest)
	if int64(len(out.Body)) <= limit {
		return out, nil
	}
	if class != mimeTextual && (!saidText || !readsAsText(out.Body)) {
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

// fetchDocumentResult reads a document. Servers send documents as text/plain
// too, so a declared text that begins like one is tried as one, and read as
// the text it says it is when no document comes of it.
func fetchDocumentResult(ctx context.Context, raw fetchResponse, bounds docext.Bounds) (FetchURLResult, error) {
	format, _ := fetchDocumentFormat(raw.ContentType, rawURLPath(raw.URL), raw.Body)
	mime, units := docformat.MIME(format), documentUnits(format)
	doc, err := docext.New(bounds).Extract(ctx, docext.Request{
		Filename: path.Base(rawURLPath(raw.URL)), MIME: mime, Bytes: raw.Body, LeadingPages: true,
	})
	if ctx.Err() != nil {
		return FetchURLResult{}, ctx.Err()
	}
	if err != nil {
		refusal := documentRefusal(err, units, bounds)
		if refusal["reason"] == "document_unreadable" && mediaTypeOnly(raw.ContentType) != mime &&
			strings.HasPrefix(mediaTypeOnly(raw.ContentType), "text/") && readsAsText(raw.Body) {
			return fetchTextResult(raw), nil
		}
		return FetchURLResult{}, documentReject(mime, refusal)
	}
	partly := doc.UnitsRead < doc.UnitCount
	if doc.ScannedNoText {
		refusal := map[string]any{"reason": "document_without_text", "document_units": units, "document_count": doc.UnitCount}
		if partly {
			refusal["reason"], refusal["document_read"] = "document_start_without_text", doc.UnitsRead
		}
		return FetchURLResult{}, documentReject(mime, refusal)
	}
	extent := ""
	if partly {
		extent = fmt.Sprintf("%s 1-%d of %d", units, doc.UnitsRead, doc.UnitCount)
	}
	if doc.TextCut {
		of := "the document"
		if partly {
			of = extent
		}
		extent = fmt.Sprintf("the first %d bytes of the text of %s", len(doc.Text), of)
	}
	return sanitizeFetchResult(FetchURLResult{URL: raw.URL, Status: raw.Status, ContentType: mime, Text: doc.Text, Extent: extent}), nil
}

// documentUnits is what a document of this format is divided into.
func documentUnits(format docformat.Format) string {
	switch format {
	case docformat.PPTX, docformat.ODP:
		return "slides"
	case docformat.XLSX, docformat.ODS:
		return "sheets"
	default:
		return "pages"
	}
}

// documentRefusal names the limit that kept a document unread, with its number.
func documentRefusal(err error, units string, bounds docext.Bounds) map[string]any {
	limit := attacherr.LimitOf(err)
	switch limit.Kind {
	case attacherr.LimitUnits:
		return map[string]any{"reason": "document_too_long", "document_units": units, "document_count": limit.Found, "document_limit": limit.Allowed}
	case attacherr.LimitSeconds:
		return map[string]any{"reason": "document_too_slow", "document_limit": limit.Allowed}
	case attacherr.LimitPartBytes:
		return map[string]any{"reason": "document_part_too_large", "document_limit": limit.Allowed}
	case attacherr.LimitExpansion:
		return map[string]any{"reason": "document_expands", "document_limit": limit.Allowed}
	}
	if attacherr.CodeOf(err) == attacherr.CodeTooLarge {
		return map[string]any{"reason": "document_reader_ended", "document_limit": bounds.MaxWorkerMemoryBytes}
	}
	return map[string]any{"reason": "document_unreadable"}
}

func documentReject(mime string, refusal map[string]any) error {
	refusal["content_type"] = mime
	return &toolrejection.ToolReject{Code: policycode.FetchUrlTypeUnsupported, Data: refusal}
}

func readsAsText(body []byte) bool { return looksMostlyText(body) && !hasNUL(body) }
