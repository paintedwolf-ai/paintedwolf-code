package pythonhttp

import (
	"encoding/base64"
	"net/url"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestPythonContractKeepsInvocationArgumentsLiteral(t *testing.T) {
	c, ok := toolcontract.Lookup("python")
	if !ok || c.SecretReferenceSurface != "" || len(c.SecretReferenceArgs) != 0 {
		t.Fatal("python invocation exposes a secret reference sink")
	}
}

func TestPreparedRequestOutsideSlots(t *testing.T) {
	ref := secretmatch.ReferenceToken("00000000-0000-4000-8000-000000000001")
	for _, tc := range []struct{ name, position, body, ctype, target, header string }{
		{name: "path", position: "url", target: "https://service.example/" + url.PathEscape(ref)},
		{name: "query", position: "url", target: "https://service.example/?a=" + url.QueryEscape(ref)},
		{name: "malformed-query", position: "url", target: "https://service.example/%zz?a=" + url.QueryEscape(ref)},
		{name: "header", position: "header_name", header: ref},
		{name: "key", position: "json_key", ctype: "application/json", body: `{"nested":[{"` + ref + `":1}]}`},
		{name: "form-name", position: "form_name", ctype: "application/x-www-form-urlencoded", body: url.QueryEscape(ref) + "=123"},
		{name: "opaque", position: "body", body: ref},
		{name: "multipart", position: "body", ctype: "multipart/form-data; boundary=abc", body: "--abc\n" + ref},
		{name: "invalid-json", position: "body", ctype: "application/json", body: `{"v":"` + ref + `"`},
		{name: "duplicates", position: "body", ctype: "application/json", body: `{"x":"` + ref + `","x":1}`},
		{name: "invalid-text", position: "body", ctype: "text/plain", body: "\xff" + ref},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := GuestHTTPRequest{Method: "POST", URL: tc.target, Headers: map[string]string{"Content-Type": tc.ctype}, BodyBase64: base64.StdEncoding.EncodeToString([]byte(tc.body))}
			if tc.header != "" {
				req.Headers[tc.header] = "value"
			}
			_, err := prepareGuestRequest(req)
			r := toolrejection.AsToolReject(err)
			if r == nil || r.Code != policycode.SecretReferenceOutsideSink || r.Data["secret_request_position"] != tc.position {
				t.Fatal("incorrect outside-sink refusal or position")
			}
		})
	}
}

func TestPreparedRequestKeepsExactOpaqueBytes(t *testing.T) {
	for _, tc := range []struct{ ctype, body string }{
		{"application/json", `{"n": 1.10, "big": 12345678901234567890, "s":"é"}`},
		{"application/json", `{"a": 1, "a": 2}`}, {"application/json", `bad{`},
		{"application/x-www-form-urlencoded", "b=2&a=1&a=&b=%7E"}, {"", "\x00\xff"},
		{"text/plain", strings.ToUpper(secretmatch.ReferenceToken("00000000-0000-4000-8000-000000000001"))},
	} {
		prepared, err := prepareGuestRequest(GuestHTTPRequest{Headers: map[string]string{"content-type": tc.ctype}, BodyBase64: base64.StdEncoding.EncodeToString([]byte(tc.body))})
		if err != nil || string(prepared.body) != tc.body {
			t.Fatal("opaque prepared body changed")
		}
	}
}

func TestPreparedReferenceFormPairLimit(t *testing.T) {
	ref := secretmatch.ReferenceToken("00000000-0000-4000-8000-000000000001")
	prefix := strings.Repeat("k=%7e&", maxReferenceFormPairs-1)
	form := prefix + "last=" + url.QueryEscape(ref)
	p := preparedHTTP{args: map[string]any{}}
	if err := p.setBody("application/x-www-form-urlencoded", []byte(form)); err != nil {
		t.Fatal("valid form at the pair limit was rejected")
	}
	fields, ok := p.args["body_form"].([]any)
	if !ok || len(fields) != maxReferenceFormPairs || fields[len(fields)-1].(map[string]any)["value"] != ref || strings.Join(p.form, "&") != form {
		t.Fatal("bounded reference form lost a field or changed its original spelling")
	}
	p = preparedHTTP{args: map[string]any{}}
	err := p.setBody("application/x-www-form-urlencoded", []byte(form+"&extra=1"))
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ToolArgsInvalid || reject.Data["reason"] != referenceFormPairLimitReason || !reject.BeforeEffect || len(p.args) != 0 || len(p.form) != 0 {
		t.Fatal("form above the pair limit was not refused before expansion")
	}
}

func TestPreparedJSONScansEscapedStringsBeforeBuilding(t *testing.T) {
	ref := secretmatch.ReferenceToken("00000000-0000-4000-8000-000000000001")
	escaped := strings.Replace(ref, "{", `\u007b`, 2)
	doc, found, position := requestJSON([]byte(`[0,{"value":"` + escaped + `"}]`))
	if doc == nil || !found || position != "" {
		t.Fatal("Unicode-escaped value reference was not selected")
	}
	_, _, position = requestJSON([]byte(`{"` + escaped + `":0}`))
	if position != "json_key" {
		t.Fatal("Unicode-escaped key reference was not refused")
	}
	ordinary := `[0,{"v":"\\u007b","v":"escaped quote: \" and \u007b"}]`
	if doc, found, pos := requestJSON([]byte(ordinary)); doc != nil || found || pos != "" {
		t.Fatal("ordinary escaped strings were materialized")
	}
}
