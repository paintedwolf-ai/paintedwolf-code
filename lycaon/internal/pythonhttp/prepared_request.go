package pythonhttp

import (
	"encoding/base64"
	"errors"
	"mime"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

var requestSlots = []string{"headers.[].value", "auth.username", "auth.password", "body_json", "body_form.[].value", "body_text"}

type preparedHTTP struct {
	args map[string]any
	body []byte
	form []string
}

func outsideRequestSlot(position string) error {
	return &toolrejection.ToolReject{Code: toolrejection.SecretReferenceOutsideSinkCode, BeforeEffect: true, SecretRequestPosition: position, Data: map[string]any{"secret_request_position": position, "python_guest": true}}
}

func prepareGuestRequest(r GuestHTTPRequest) (preparedHTTP, error) {
	decodedURL := secretmatch.DecodeURLText(r.URL, false)
	if secretmatch.ContainsReferenceToken(r.URL) || secretmatch.ContainsReferenceToken(decodedURL) {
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
				user, password, valid := strings.Cut(string(buf), ":")
				if err == nil && valid && secretmatch.ContainsReferenceToken(string(buf)) {
					args["auth"] = map[string]any{"scheme": "basic", "username": user, "password": password}
					continue
				}
				if secretmatch.ContainsReferenceToken(value) || secretmatch.ContainsReferenceToken(string(buf)) {
					return preparedHTTP{}, outsideRequestSlot("header")
				}
			}
		}
		headers = append(headers, map[string]any{"name": k, "value": value})
	}
	args["headers"] = headers
	p := preparedHTTP{args: args}
	if r.BodyBase64 != "" {
		body, err := base64.StdEncoding.DecodeString(r.BodyBase64)
		if err != nil {
			return preparedHTTP{}, errors.New("invalid prepared request body")
		}
		if err = p.setBody(contentType, body); err != nil {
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
			p.args["body_json"] = doc
			p.body = nil
			return nil
		}
	case contentType == "application/x-www-form-urlencoded":
		var fields []any
		var found, invalid bool
		pairs := strings.Split(string(body), "&")
		for _, pair := range pairs {
			rawName, rawValue, _ := strings.Cut(pair, "=")
			name, nameErr := url.QueryUnescape(rawName)
			value, valueErr := url.QueryUnescape(rawValue)
			if secretmatch.ContainsReferenceToken(name) {
				return outsideRequestSlot("form_name")
			}
			invalid = invalid || nameErr != nil || valueErr != nil
			found = found || secretmatch.ContainsReferenceToken(value)
			fields = append(fields, map[string]any{"name": name, "value": value})
		}
		if found {
			if invalid {
				return outsideRequestSlot("body")
			}
			p.args["body_form"] = fields
			p.form = pairs
			p.body = nil
			return nil
		}
	case strings.HasPrefix(contentType, "text/") && utf8.Valid(body):
		if secretmatch.ContainsReferenceToken(string(body)) {
			p.args["body_text"] = string(body)
			p.body = nil
		}
		return nil
	}
	if secretmatch.ContainsReferenceToken(string(body)) {
		return outsideRequestSlot("body")
	}
	return nil
}
