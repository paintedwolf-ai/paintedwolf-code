package pythonhttp

import (
	"encoding/base64"
	"errors"
	"mime"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/limits"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// The http_request arguments a guest request fills with guest values. The
// request builder writes these keys, and requestSlots, the positions a secret
// reference may resolve in, are spelled from the same keys.
const (
	argHeaders    = "headers"
	argAuth       = "auth"
	argBodyJSON   = "body_json"
	argBodyForm   = "body_form"
	argBodyText   = "body_text"
	fieldValue    = "value"
	fieldUsername = "username"
	fieldPassword = "password"
)

var requestSlots = []string{
	argHeaders + ".[]." + fieldValue, argAuth + "." + fieldUsername, argAuth + "." + fieldPassword,
	argBodyJSON, argBodyForm + ".[]." + fieldValue, argBodyText,
}

type preparedHTTP struct {
	args map[string]any
	body []byte
	form []string
}

func outsideRequestSlot(position string) error {
	return &toolrejection.ToolReject{Code: toolrejection.SecretReferenceOutsideSinkCode, BeforeEffect: true, SecretRequestPosition: position, Data: map[string]any{"secret_request_position": position, "python_guest": true}}
}

func urlHoldsReference(raw string) bool {
	return secretmatch.ContainsReferenceToken(raw) || secretmatch.ContainsReferenceToken(secretmatch.DecodeURLText(raw, false))
}

func prepareGuestRequest(r GuestHTTPRequest) (preparedHTTP, error) {
	if r.OversizedBody {
		return preparedHTTP{}, toolrejection.BodyTooLarge(limits.HTTPRequestBodyBytes).Reject("python")
	}
	if urlHoldsReference(r.URL) {
		return preparedHTTP{}, outsideRequestSlot("url")
	}
	args := map[string]any{"url": r.URL, "method": r.Method, "redirects": r.Redirects}
	if r.TimeoutMillis > 0 {
		args["timeout_ms"] = r.TimeoutMillis
	}
	keys := make([]string, 0, len(r.Headers))
	for k := range r.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var headers []any
	var contentType string
	for _, k := range keys {
		if secretmatch.ContainsReferenceToken(k) {
			return preparedHTTP{}, outsideRequestSlot("header_name")
		}
		value := r.Headers[k]
		switch strings.ToLower(k) {
		case "host":
			if secretmatch.ContainsReferenceToken(value) {
				return preparedHTTP{}, outsideRequestSlot("url")
			}
			args["host_header"] = value
			continue
		case "content-length", "accept-encoding", "connection", "transfer-encoding":
			continue
		case "content-type":
			contentType, _, _ = mime.ParseMediaType(value)
		case "authorization":
			scheme, encoded, ok := strings.Cut(value, " ")
			if ok && strings.EqualFold(scheme, "Basic") {
				buf, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
				user, password, valid := secretmatch.CutBasicCredentials(string(buf))
				if err == nil && valid && secretmatch.ContainsReferenceToken(string(buf)) {
					args[argAuth] = map[string]any{"scheme": "basic", fieldUsername: user, fieldPassword: password}
					continue
				}
				if secretmatch.ContainsReferenceToken(value) || secretmatch.ContainsReferenceToken(string(buf)) {
					return preparedHTTP{}, outsideRequestSlot("header")
				}
			}
		}
		headers = append(headers, map[string]any{"name": k, fieldValue: value})
	}
	args[argHeaders] = headers
	p := preparedHTTP{args: args}
	if r.BodyBase64 != "" {
		body, err := base64.StdEncoding.DecodeString(r.BodyBase64)
		if err != nil {
			return preparedHTTP{}, errors.New("invalid prepared request body")
		}
		if err := p.setBody(contentType, body); err != nil {
			return preparedHTTP{}, err
		}
	}
	return p, nil
}

func (p *preparedHTTP) setBody(contentType string, body []byte) error {
	p.body = body
	switch {
	case contentType == "application/json" && utf8.Valid(body):
		doc, found, badPosition := requestJSON(body)
		if badPosition != "" {
			return outsideRequestSlot(badPosition)
		}
		if found {
			p.args[argBodyJSON] = doc
			p.body = nil
			return nil
		}
	case contentType == "application/x-www-form-urlencoded":
		return p.setForm(body)

	case strings.HasPrefix(contentType, "text/") && utf8.Valid(body):
		if secretmatch.ContainsReferenceToken(string(body)) {
			p.args[argBodyText] = string(body)
			p.body = nil
		}
		return nil
	}
	if secretmatch.ContainsReferenceToken(string(body)) {
		return outsideRequestSlot("body")
	}
	return nil
}

// maxReferenceFormPairs bounds the host-side field maps needed for substitution.
// Ordinary forms retain their prepared bytes and use only the HTTP body limit.
const maxReferenceFormPairs = 1024

const referenceFormPairLimitReason = "managed_reference_form_pair_limit"

func (p *preparedHTTP) setForm(body []byte) error {
	raw := string(body)
	// A complete token cannot cross a literal form delimiter. Plus decodes
	// to whitespace, which cannot appear inside the reference grammar.
	if !secretmatch.ContainsReferenceToken(raw) && (!strings.Contains(raw, "%") ||
		!secretmatch.ContainsReferenceToken(secretmatch.DecodeURLText(raw, false))) {
		return nil
	}
	if strings.Count(raw, "&") >= maxReferenceFormPairs {
		return &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", BeforeEffect: true,
			Data: map[string]any{"tool": "python", "reason": referenceFormPairLimitReason}}
	}
	pairs := strings.Split(raw, "&")
	fields := make([]any, 0, len(pairs))
	for _, pair := range pairs {
		rawName, rawValue, _ := strings.Cut(pair, "=")
		name := secretmatch.DecodeURLText(rawName, true)
		if secretmatch.ContainsReferenceToken(name) {
			return outsideRequestSlot("form_name")
		}
		fields = append(fields, map[string]any{"name": name, fieldValue: secretmatch.DecodeURLText(rawValue, true)})
	}
	p.args[argBodyForm] = fields
	p.form = pairs
	p.body = nil
	return nil
}
